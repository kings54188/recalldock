package opsstore

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
	"recalldock.local/recalldock/internal/filelock"
	"recalldock.local/recalldock/internal/privatefs"
)

// deterministicSnapshotsDDL intentionally omits a foreign key to workspaces(id)
// so background automatic snapshots (NoCreateRootMarker: true) can persist by
// canonical root without ever creating <cwd>/.recalldock/ops-root.json.
const deterministicSnapshotsDDL = `
CREATE TABLE IF NOT EXISTS deterministic_snapshots (
 workspace TEXT NOT NULL,
 slot_key TEXT NOT NULL,
 kind TEXT NOT NULL DEFAULT 'deterministic_snapshot',
 root TEXT NOT NULL DEFAULT '',
 lane TEXT NOT NULL DEFAULT '',
 host TEXT NOT NULL DEFAULT '',
 host_session_id TEXT NOT NULL DEFAULT '',
 session_path TEXT NOT NULL DEFAULT '',
 goal TEXT NOT NULL DEFAULT '',
 summary TEXT NOT NULL DEFAULT '',
 card TEXT NOT NULL,
 char_count INTEGER NOT NULL DEFAULT 0,
 truncated INTEGER NOT NULL DEFAULT 0,
 redacted_count INTEGER NOT NULL DEFAULT 0,
 anomaly_score REAL NOT NULL DEFAULT 0,
 trigger_reason TEXT NOT NULL DEFAULT '',
 section_status TEXT NOT NULL DEFAULT '{}',
 captured_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 PRIMARY KEY(workspace, slot_key)
);`

const schema = `
CREATE TABLE IF NOT EXISTS ops_metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS workspaces (id TEXT PRIMARY KEY, root TEXT NOT NULL UNIQUE, identity TEXT NOT NULL UNIQUE);
CREATE TABLE IF NOT EXISTS tasks (
 workspace TEXT NOT NULL REFERENCES workspaces(id), lane TEXT NOT NULL,
 generation INTEGER NOT NULL, checkpoint_id INTEGER, goal TEXT NOT NULL,
 status TEXT NOT NULL, needs_check INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL,
 PRIMARY KEY(workspace,lane)
);
CREATE TABLE IF NOT EXISTS checkpoints (
 id INTEGER PRIMARY KEY AUTOINCREMENT, workspace TEXT NOT NULL, lane TEXT NOT NULL,
 generation INTEGER NOT NULL, goal TEXT NOT NULL, status TEXT NOT NULL, needs_check INTEGER NOT NULL,
 body TEXT NOT NULL, writer TEXT, created_at TEXT NOT NULL, UNIQUE(workspace,lane,generation),
 FOREIGN KEY(workspace,lane) REFERENCES tasks(workspace,lane)
);
CREATE TABLE IF NOT EXISTS operations (
 workspace TEXT NOT NULL, lane TEXT NOT NULL, id TEXT NOT NULL, fingerprint TEXT NOT NULL,
 status TEXT NOT NULL, evidence TEXT NOT NULL, PRIMARY KEY(workspace,lane,id),
 FOREIGN KEY(workspace,lane) REFERENCES tasks(workspace,lane)
);
CREATE TABLE IF NOT EXISTS events (
 workspace TEXT NOT NULL, lane TEXT NOT NULL, id TEXT NOT NULL, digest TEXT NOT NULL,
 generation INTEGER NOT NULL, body TEXT NOT NULL,
 PRIMARY KEY(workspace,lane,id,digest), FOREIGN KEY(workspace,lane,generation) REFERENCES checkpoints(workspace,lane,generation)
);
CREATE TABLE IF NOT EXISTS tool_catalog (
 server TEXT NOT NULL, name TEXT NOT NULL, config_hash TEXT NOT NULL, schema_hash TEXT NOT NULL,
 summary TEXT NOT NULL, schema_json TEXT NOT NULL, updated_at TEXT NOT NULL,
 PRIMARY KEY(server,name)
);
CREATE TABLE IF NOT EXISTS host_sessions (
 id TEXT PRIMARY KEY, host TEXT NOT NULL, root TEXT NOT NULL, identity TEXT NOT NULL,
 started_at TEXT NOT NULL, ended_at TEXT
);` + deterministicSnapshotsDDL

func Open(dir string, write bool) (*Store, error) {
	return OpenWithBusyTimeout(dir, write, 5*time.Second)
}

func OpenWithBusyTimeout(dir string, write bool, busyTimeout time.Duration) (*Store, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("operations data directory must be absolute")
	}
	deadline := time.Now()
	if busyTimeout > 0 {
		deadline = deadline.Add(busyTimeout)
	}
	if write {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	if !write {
		if _, err := os.Lstat(filepath.Join(dir, "operations.db")); err != nil {
			return nil, err
		}
	}
	dir, err := privatefs.DataDir(dir, write)
	if err != nil {
		return nil, fmt.Errorf("operations database: %w", err)
	}
	path := filepath.Join(dir, "operations.db")
	lockPath := filepath.Join(dir, ".operations.init.lock")
	var initLock *filelock.Lock
	releaseInitLock := func() {
		if initLock != nil {
			_ = initLock.Release()
			initLock = nil
		}
	}
	defer releaseInitLock()

	if err := privatefs.SQLiteFiles(path, write); err != nil {
		return nil, fmt.Errorf("operations database: %w", err)
	}
	info, err := os.Lstat(path)
	if write && (errors.Is(err, os.ErrNotExist) || (err == nil && info.Mode().IsRegular() && info.Size() == 0)) {
		initLock, err = acquireOpsInitLock(lockPath, deadline)
		if err != nil {
			return nil, err
		}
		info, err = os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			f, createErr := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if createErr == nil {
				createErr = f.Close()
			}
			if createErr != nil && !errors.Is(createErr, os.ErrExist) {
				return nil, createErr
			}
			info, err = os.Lstat(path)
		}
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("operations database must be a regular file, not a symlink")
	}
	mode := "ro"
	if write {
		mode = "rw"
	}
	uri := sqliteFileURI(path, fmt.Sprintf("mode=%s&_pragma=busy_timeout(%d)&_pragma=foreign_keys(1)&_txlock=immediate", mode, busyTimeout.Milliseconds()))
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, dir: dir, ownsDB: true}
	ok := false
	defer func() {
		if !ok {
			db.Close()
		}
	}()

	inspectSchema := func() (tables, metadata int, err error) {
		err = retrySQLiteBusy(deadline, func() error {
			return db.QueryRow("SELECT count(*), coalesce(sum(name='ops_metadata'),0) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&tables, &metadata)
		})
		return tables, metadata, err
	}

	tables, metadata, err := inspectSchema()
	if err != nil {
		return nil, err
	}
	if err := privatefs.SQLiteFiles(path, write); err != nil {
		return nil, fmt.Errorf("operations database: %w", err)
	}
	if tables > 0 && metadata == 0 {
		return nil, errors.New("not an operations database; refusing to modify another store")
	}
	if metadata != 0 {
		if err := retrySQLiteBusy(deadline, s.verify); err != nil {
			return nil, err
		}
		if !write {
			ok = true
			return s, nil
		}
		ready, err := s.isCurrentWriteReady(deadline)
		if err != nil {
			return nil, err
		}
		if ready {
			if err := privatefs.SQLiteFiles(path, true); err != nil {
				return nil, fmt.Errorf("operations database: %w", err)
			}
			ok = true
			return s, nil
		}
	} else if !write {
		return nil, errors.New("operations database is not initialized")
	}

	// Serialize initial WAL transition and schema DDL/migrations across
	// concurrent processes so rollback->WAL switch never races into SQLITE_BUSY.
	if initLock == nil {
		initLock, err = acquireOpsInitLock(lockPath, deadline)
		if err != nil {
			return nil, err
		}
		tables, metadata, err = inspectSchema()
		if err != nil {
			return nil, err
		}
		if tables > 0 && metadata == 0 {
			return nil, errors.New("not an operations database; refusing to modify another store")
		}
		if metadata != 0 {
			if err := retrySQLiteBusy(deadline, s.verify); err != nil {
				return nil, err
			}
			ready, err := s.isCurrentWriteReady(deadline)
			if err != nil {
				return nil, err
			}
			if ready {
				if err := privatefs.SQLiteFiles(path, true); err != nil {
					return nil, fmt.Errorf("operations database: %w", err)
				}
				ok = true
				return s, nil
			}
		}
	}

	if err := retrySQLiteBusy(deadline, func() error {
		_, execErr := db.Exec("PRAGMA journal_mode=WAL")
		return execErr
	}); err != nil {
		return nil, err
	}
	if err := privatefs.SQLiteFiles(path, true); err != nil {
		return nil, fmt.Errorf("operations database: %w", err)
	}
	if err := retrySQLiteBusy(deadline, func() error {
		tx, beginErr := db.Begin()
		if beginErr != nil {
			return beginErr
		}
		defer tx.Rollback()
		if _, execErr := tx.Exec(schema); execErr != nil {
			return execErr
		}
		if _, execErr := tx.Exec("INSERT OR IGNORE INTO ops_metadata(key,value) VALUES ('kind','operations'),('schema_version','2'),('store_id',?)", "ops-"+randomID()); execErr != nil {
			return execErr
		}
		if migErr := migrateWriterSchema(tx); migErr != nil {
			return migErr
		}
		if snapErr := ensureDeterministicSnapshotsSchema(tx); snapErr != nil {
			return snapErr
		}
		return tx.Commit()
	}); err != nil {
		return nil, err
	}
	if err := retrySQLiteBusy(deadline, s.verify); err != nil {
		return nil, err
	}
	if err := privatefs.SQLiteFiles(path, true); err != nil {
		return nil, fmt.Errorf("operations database: %w", err)
	}
	ok = true
	return s, nil
}

func acquireOpsInitLock(lockPath string, deadline time.Time) (*filelock.Lock, error) {
	backoff := 2 * time.Millisecond
	for {
		lock, err := filelock.TryAcquire(lockPath)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, filelock.ErrUnavailable) {
			return nil, err
		}
		if !time.Now().Before(deadline) {
			return nil, errors.New("database lock timeout: operations database initialization is busy")
		}
		sleep := backoff
		if rem := time.Until(deadline); rem < sleep {
			sleep = rem
		}
		if sleep > 0 {
			time.Sleep(sleep)
		}
		if backoff < 25*time.Millisecond {
			backoff *= 2
		}
	}
}

func isSQLiteBusyError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

func retrySQLiteBusy(deadline time.Time, fn func() error) error {
	backoff := 2 * time.Millisecond
	for {
		err := fn()
		if err == nil || !isSQLiteBusyError(err) || !time.Now().Before(deadline) {
			return err
		}
		sleep := backoff
		if rem := time.Until(deadline); rem < sleep {
			sleep = rem
		}
		if sleep > 0 {
			time.Sleep(sleep)
		}
		if backoff < 25*time.Millisecond {
			backoff *= 2
		}
	}
}

func sqliteFileURI(path, rawQuery string) string {
	slashed := filepath.ToSlash(filepath.Clean(path))
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return (&url.URL{Scheme: "file", Path: slashed, RawQuery: rawQuery}).String()
}

func (s *Store) isCurrentWriteReady(deadline time.Time) (bool, error) {
	if !s.hasWriterColumn || !s.hasDeterministicSnapshotTable() {
		return false, nil
	}
	var ready bool
	err := retrySQLiteBusy(deadline, func() error {
		var version, journalMode string
		if err := s.db.QueryRow("SELECT value FROM ops_metadata WHERE key='schema_version'").Scan(&version); err != nil {
			return err
		}
		if version != "2" {
			ready = false
			return nil
		}
		if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
			return err
		}
		if !strings.EqualFold(strings.TrimSpace(journalMode), "wal") {
			ready = false
			return nil
		}
		var hostSessions int
		if err := s.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='host_sessions'").Scan(&hostSessions); err != nil {
			return err
		}
		if hostSessions == 0 {
			ready = false
			return nil
		}
		var snapCols int
		if err := s.db.QueryRow("SELECT count(*) FROM pragma_table_info('deterministic_snapshots') WHERE name IN ('root','anomaly_score','trigger_reason')").Scan(&snapCols); err != nil {
			return err
		}
		ready = snapCols == 3
		return nil
	})
	return ready, err
}

func (s *Store) verify() error {
	var kind, version string
	if err := s.db.QueryRow("SELECT (SELECT value FROM ops_metadata WHERE key='kind'), (SELECT value FROM ops_metadata WHERE key='schema_version'), (SELECT value FROM ops_metadata WHERE key='store_id')").Scan(&kind, &version, &s.ID); err != nil {
		return err
	}
	if kind != "operations" || (version != "1" && version != "2") || !strings.HasPrefix(s.ID, "ops-") {
		return errors.New("unsupported operations database identity or schema")
	}
	var columns int
	if err := s.db.QueryRow("SELECT count(*) FROM pragma_table_info('checkpoints') WHERE name='writer'").Scan(&columns); err != nil {
		return err
	}
	s.hasWriterColumn = columns != 0
	if version == "2" && !s.hasWriterColumn {
		return errors.New("operations writer schema is incomplete")
	}
	var snapTables int
	if err := s.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='deterministic_snapshots'").Scan(&snapTables); err != nil {
		return err
	}
	s.setHasDeterministicSnapshotTable(snapTables != 0)
	return nil
}

func migrateWriterSchema(tx *sql.Tx) error {
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM pragma_table_info('checkpoints') WHERE name='writer'").Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		if _, err := tx.Exec("ALTER TABLE checkpoints ADD COLUMN writer TEXT"); err != nil {
			return err
		}
	}
	_, err := tx.Exec("UPDATE ops_metadata SET value='2' WHERE key='schema_version'")
	return err
}

func ensureDeterministicSnapshotsSchema(tx *sql.Tx) error {
	if _, err := tx.Exec(deterministicSnapshotsDDL); err != nil {
		return err
	}
	// Idempotently add Phase 2 columns if migrating an earlier Phase 1 table.
	cols := []struct {
		name string
		ddl  string
	}{
		{"root", "ALTER TABLE deterministic_snapshots ADD COLUMN root TEXT NOT NULL DEFAULT ''"},
		{"anomaly_score", "ALTER TABLE deterministic_snapshots ADD COLUMN anomaly_score REAL NOT NULL DEFAULT 0"},
		{"trigger_reason", "ALTER TABLE deterministic_snapshots ADD COLUMN trigger_reason TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range cols {
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM pragma_table_info('deterministic_snapshots') WHERE name=?", c.name).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if _, err := tx.Exec(c.ddl); err != nil {
				return err
			}
		}
	}
	return nil
}
