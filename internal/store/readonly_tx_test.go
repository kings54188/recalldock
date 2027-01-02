package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestReadOnlyStoreMethodsDoNotTakeWriteLock(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.SQLiteBusyTimeout = 100 * time.Millisecond
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	id := seedHistoryObservation(t, s)
	obs, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("GetObservation: %v", err)
	}

	holder, err := sql.Open("sqlite", sqliteFileURI(filepath.Join(cfg.DataDir, "recalldock.db"), "mode=rw&_txlock=immediate&_pragma=busy_timeout(0)"))
	if err != nil {
		t.Fatalf("open holder: %v", err)
	}
	defer holder.Close()
	holder.SetMaxOpenConns(1)
	htx, err := holder.Begin()
	if err != nil {
		t.Fatalf("holder begin: %v", err)
	}
	defer htx.Rollback()
	if _, err := htx.Exec(`INSERT INTO sessions (id, project, directory) VALUES ('holder-session', 'history-project', '/tmp')`); err == nil {
		// Lock is already held by BEGIN IMMEDIATE; ignore write success if any.
	}

	check := func(name string, err error) {
		t.Helper()
		if isRetryableSQLiteLockError(err) {
			t.Fatalf("%s contended for write lock: %v", name, err)
		}
	}
	if _, err := s.StatsForProject("history-project"); err != nil {
		check("StatsForProject", err)
	}
	if _, err := s.SelectObservationForEdit(id); err != nil {
		check("SelectObservationForEdit", err)
	}
	if _, err := s.ObservationSnapshotMetadata(obs); err != nil {
		check("ObservationSnapshotMetadata", err)
	}
	if _, err := s.ObservationHistory(id, false, 5, 0); err != nil {
		check("ObservationHistory", err)
	}
	if _, err := s.ObservationVersion(id, 1, false); err != nil {
		check("ObservationVersion", err)
	}
}
