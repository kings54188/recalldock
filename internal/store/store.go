// Package store implements the persistent memory engine for RecallDock.
//
// It uses SQLite with FTS5 full-text search to store and retrieve observations.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"recalldock.local/recalldock/internal/privatefs"
	"runtime"
	"sync/atomic"
	"time"
)

func DefaultConfig() (Config, error) {
	if runtime.GOOS == "windows" {
		if dataDir := DefaultDataDirForHome(""); dataDir != "" {
			return Config{
				DataDir:              dataDir,
				MaxObservationLength: 50000,
				MaxContextResults:    20,
				MaxSearchResults:     20,
				DedupeWindow:         15 * time.Minute,
				DependencyMaxDepth:   16,
			}, nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, fmt.Errorf("recalldock: determine home directory: %w", err)
	}
	return Config{
		DataDir:              DefaultDataDirForHome(home),
		MaxObservationLength: 50000,
		MaxContextResults:    20,
		MaxSearchResults:     20,
		DedupeWindow:         15 * time.Minute,
		DependencyMaxDepth:   16,
	}, nil
}

// FallbackConfig returns a Config with the given DataDir and default values.
// Use this when DefaultConfig fails and you have resolved the home directory
// through alternative means.
func FallbackConfig(dataDir string) Config {
	return Config{
		DataDir:              dataDir,
		MaxObservationLength: 50000,
		MaxContextResults:    20,
		MaxSearchResults:     20,
		DedupeWindow:         15 * time.Minute,
		DependencyMaxDepth:   16,
	}
}

// MaxObservationLength returns the configured maximum content length for observations.
func (s *Store) MaxObservationLength() int {
	return s.cfg.MaxObservationLength
}

// ─── Store ───────────────────────────────────────────────────────────────────

type Store struct {
	db              *sql.DB
	cfg             Config
	hooks           storeHooks
	hasNonASCIISeen atomic.Bool
	cjkPreview      cjkPreviewCache
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

type queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

type rowScanner interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close() error
}

type sqlRowScanner struct {
	rows *sql.Rows
}

func (r sqlRowScanner) Next() bool {
	return r.rows.Next()
}

func (r sqlRowScanner) Scan(dest ...any) error {
	return r.rows.Scan(dest...)
}

func (r sqlRowScanner) Err() error {
	return r.rows.Err()
}

func (r sqlRowScanner) Close() error {
	return r.rows.Close()
}

func closeRowsWithError(rows rowScanner, err error) error {
	if closeErr := rows.Close(); closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return err
}

type storeHooks struct {
	exec    func(db execer, query string, args ...any) (sql.Result, error)
	query   func(db queryer, query string, args ...any) (*sql.Rows, error)
	queryIt func(db queryer, query string, args ...any) (rowScanner, error)
	beginTx func(db *sql.DB) (*sql.Tx, error)
	commit  func(tx *sql.Tx) error
}

func defaultStoreHooks() storeHooks {
	return storeHooks{
		exec: func(db execer, query string, args ...any) (sql.Result, error) {
			return db.Exec(query, args...)
		},
		query: func(db queryer, query string, args ...any) (*sql.Rows, error) {
			return db.Query(query, args...)
		},
		queryIt: func(db queryer, query string, args ...any) (rowScanner, error) {
			rows, err := db.Query(query, args...)
			if err != nil {
				return nil, err
			}
			return sqlRowScanner{rows: rows}, nil
		},
		beginTx: func(db *sql.DB) (*sql.Tx, error) {
			return db.Begin()
		},
		commit: func(tx *sql.Tx) error {
			return tx.Commit()
		},
	}
}

// DB returns the underlying *sql.DB. Intended for test helpers and integration
// tests that need to inject raw rows (e.g. legacy data with non-normalized
// project names) without going through the Store's public API.
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) execHook(db execer, query string, args ...any) (sql.Result, error) {
	if s.hooks.exec != nil {
		return s.hooks.exec(db, query, args...)
	}
	return db.Exec(query, args...)
}

func (s *Store) queryHook(db queryer, query string, args ...any) (*sql.Rows, error) {
	if s.hooks.query != nil {
		return s.hooks.query(db, query, args...)
	}
	return db.Query(query, args...)
}

func (s *Store) queryItHook(db queryer, query string, args ...any) (rowScanner, error) {
	if s.hooks.queryIt != nil {
		return s.hooks.queryIt(db, query, args...)
	}
	rows, err := s.queryHook(db, query, args...)
	if err != nil {
		return nil, err
	}
	return sqlRowScanner{rows: rows}, nil
}

func (s *Store) beginTxHook() (*sql.Tx, error) {
	if s.hooks.beginTx != nil {
		return s.hooks.beginTx(s.db)
	}
	return s.db.Begin()
}

func (s *Store) commitHook(tx *sql.Tx) error {
	if s.hooks.commit != nil {
		return s.hooks.commit(tx)
	}
	return tx.Commit()
}

func New(cfg Config) (*Store, error) {
	if !filepath.IsAbs(cfg.DataDir) {
		return nil, fmt.Errorf("recalldock: data directory must be an absolute path, got %q — set RECALLDOCK_DATA_DIR or ensure your home directory is resolvable", cfg.DataDir)
	}
	requireExisting := cfg.RequireExisting || cfg.ReadOnly
	writePerm := !cfg.ReadOnly
	if requireExisting {
		info, err := os.Lstat(filepath.Join(cfg.DataDir, "recalldock.db"))
		if errors.Is(err, os.ErrNotExist) || err == nil && info.Mode().IsRegular() && info.Size() == 0 {
			return nil, ErrStoreNotInitialized
		}
		if err != nil {
			return nil, err
		}
	} else if err := os.MkdirAll(cfg.DataDir, 0700); err != nil {
		return nil, fmt.Errorf("recalldock: create data dir: %w", err)
	}
	dir, err := privatefs.DataDir(cfg.DataDir, writePerm)
	if err != nil {
		return nil, fmt.Errorf("recalldock: %w", err)
	}
	cfg.DataDir = normalizePath(dir)
	dbPath := filepath.Join(cfg.DataDir, "recalldock.db")
	if err := privatefs.SQLiteFiles(dbPath, writePerm); err != nil {
		return nil, fmt.Errorf("recalldock: %w", err)
	}
	// _txlock=immediate matches internal/opsstore so both databases open
	// transactions the same way: a DEFERRED transaction that reads before it
	// writes must upgrade to a write lock, and SQLite does not retry that
	// upgrade when another writer is active, so busy_timeout never covers it.
	mode := "rwc"
	if cfg.ReadOnly {
		mode = "ro"
	} else if requireExisting {
		mode = "rw"
	}
	dsn := sqliteFileURI(dbPath, "mode="+mode+"&_txlock=immediate")
	db, err := openDB("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("recalldock: open database: %w", err)
	}
	initialized := false
	defer func() {
		if !initialized {
			_ = db.Close()
		}
	}()
	db.SetMaxOpenConns(1)
	if err := preflightExpectedStoreID(db, cfg.ExpectedStoreID, dbPath); err != nil {
		return nil, err
	}

	busyTimeout := cfg.SQLiteBusyTimeout
	if busyTimeout <= 0 {
		busyTimeout = 5 * time.Second
	}
	// SQLite performance pragmas
	pragmas := []string{
		// Install the busy handler before journal mode can contend with another opener.
		fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout.Milliseconds()),
		"PRAGMA foreign_keys = ON",
	}
	if !cfg.ReadOnly {
		pragmas = []string{
			fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout.Milliseconds()),
			"PRAGMA journal_mode = WAL",
			"PRAGMA synchronous = NORMAL",
			"PRAGMA foreign_keys = ON",
		}
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			return nil, fmt.Errorf("recalldock: pragma %q: %w", p, err)
		}
	}
	s := &Store{db: db, cfg: cfg, hooks: defaultStoreHooks()}
	if !cfg.ReadOnly {
		if err := s.migrate(); err != nil {
			return nil, fmt.Errorf("recalldock: migration: %w", err)
		}
	}
	if err := s.verifyExpectedStoreID(); err != nil {
		return nil, err
	}
	if !cfg.ReadOnly {
		if err := s.repairEnrolledProjectSyncMutations(); err != nil {
			return nil, fmt.Errorf("recalldock: repair enrolled sync journal: %w", err)
		}
	}

	// The first migration can create both WAL sidecars.
	if err := privatefs.SQLiteFiles(dbPath, writePerm); err != nil {
		return nil, fmt.Errorf("recalldock: %w", err)
	}
	initialized = true
	return s, nil
}

// newWithoutRepair is the same as New but skips repairEnrolledProjectSyncMutations.
// It exists solely to support tests that need to seed data and call repair manually.
func newWithoutRepair(cfg Config) (*Store, error) {
	if !filepath.IsAbs(cfg.DataDir) {
		return nil, fmt.Errorf("recalldock: data directory must be an absolute path, got %q — set RECALLDOCK_DATA_DIR or ensure your home directory is resolvable", cfg.DataDir)
	}
	if err := os.MkdirAll(cfg.DataDir, 0755); err != nil {
		return nil, fmt.Errorf("recalldock: create data dir: %w", err)
	}
	cfg.DataDir = canonicalDataDir(cfg.DataDir)

	dbPath := filepath.Join(cfg.DataDir, "recalldock.db")
	db, err := openDB("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("recalldock: open database: %w", err)
	}
	initialized := false
	defer func() {
		if !initialized {
			_ = db.Close()
		}
	}()
	db.SetMaxOpenConns(1)
	if err := preflightExpectedStoreID(db, cfg.ExpectedStoreID, dbPath); err != nil {
		return nil, err
	}

	pragmas := []string{
		// Install the busy handler before journal mode can contend with another opener.
		"PRAGMA busy_timeout = 5000",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA foreign_keys = ON",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			return nil, fmt.Errorf("recalldock: pragma %q: %w", p, err)
		}
	}

	s := &Store{db: db, cfg: cfg, hooks: defaultStoreHooks()}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("recalldock: migration: %w", err)
	}
	if err := s.verifyExpectedStoreID(); err != nil {
		return nil, err
	}
	initialized = true
	return s, nil
}

func (s *Store) Close() error {
	s.cjkPreview.mu.Lock()
	defer s.cjkPreview.mu.Unlock()
	if s.cjkPreview.index != nil {
		s.cjkPreview.index.Close()
		s.cjkPreview.index = nil
	}
	return s.db.Close()
}

// DataDirectory returns the canonical data directory of this store.
func (s *Store) DataDirectory() string {
	return s.cfg.DataDir
}
