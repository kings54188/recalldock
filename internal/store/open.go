package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

func canonicalDataDir(path string) string {
	path = normalizePath(path)
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return normalizePath(resolved)
	}
	return path
}

// Identity returns the persistent store ID together with the exact local paths
// used by this process. It does not expose database contents.
func (s *Store) Identity() (StoreIdentity, error) {
	var storeID string
	if err := s.db.QueryRow(`SELECT value FROM store_metadata WHERE key = 'store_id'`).Scan(&storeID); err != nil {
		return StoreIdentity{}, fmt.Errorf("read store identity: %w", err)
	}
	storeID = strings.TrimSpace(storeID)
	if storeID == "" {
		return StoreIdentity{}, errors.New("read store identity: store_id is empty")
	}
	return StoreIdentity{
		StoreID:      storeID,
		DataDir:      s.cfg.DataDir,
		DatabasePath: filepath.Join(s.cfg.DataDir, "recalldock.db"),
	}, nil
}

func (s *Store) verifyExpectedStoreID() error {
	expected := strings.TrimSpace(s.cfg.ExpectedStoreID)
	if expected == "" {
		return nil
	}
	identity, err := s.Identity()
	if err != nil {
		return err
	}
	if identity.StoreID == expected {
		return nil
	}
	return &StoreIdentityMismatchError{
		Expected: expected,
		Actual:   identity.StoreID,
		Path:     identity.DatabasePath,
	}
}

// preflightExpectedStoreID verifies an explicitly pinned store before any
// pragma, migration, or repair can write to it. A legacy/uninitialized store
// must first be opened without a pin to receive an identity, then reopened
// with the returned store_id.
func preflightExpectedStoreID(db *sql.DB, expected, dbPath string) error {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return nil
	}
	var actual string
	if err := db.QueryRow(`SELECT value FROM store_metadata WHERE key = 'store_id'`).Scan(&actual); err != nil {
		return &StoreIdentityMismatchError{
			Expected: expected,
			Actual:   "<unavailable>",
			Path:     dbPath,
		}
	}
	actual = strings.TrimSpace(actual)
	if actual == expected {
		return nil
	}
	if actual == "" {
		actual = "<unavailable>"
	}
	return &StoreIdentityMismatchError{
		Expected: expected,
		Actual:   actual,
		Path:     dbPath,
	}
}

// ─── Migrations ──────────────────────────────────────────────────────────────
