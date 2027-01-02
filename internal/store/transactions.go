package store

import (
	"database/sql"
	"errors"
	"modernc.org/sqlite"
	"strings"
	"time"
)

func (s *Store) withTx(fn func(tx *sql.Tx) error) error {
	return withSQLiteWriteRetry(func() error {
		tx, err := s.beginTxHook()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := fn(tx); err != nil {
			return err
		}
		return s.commitHook(tx)
	})
}

func withSQLiteWriteRetry(fn func() error) error {
	var lastErr error
	for attempt := 0; attempt <= len(sqliteWriteRetryBackoffs); attempt++ {
		if err := fn(); err != nil {
			lastErr = err
			if !isRetryableSQLiteLockError(err) || attempt == len(sqliteWriteRetryBackoffs) {
				return err
			}
			time.Sleep(sqliteWriteRetryBackoffs[attempt])
			continue
		}
		return nil
	}
	return lastErr
}

// isTransientDeferredApplyError reports whether a deferred relation replay
// failure may succeed later (missing FK, transient SQLite lock/IO/storage
// contention) rather than a permanent payload defect.
func isTransientDeferredApplyError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrRelationFKMissing) || isRetryableSQLiteLockError(err) {
		return true
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() & 0xff {
		case 2, 5, 6, 7, 9, 10, 13, 14, 15: // INTERNAL, BUSY, LOCKED, NOMEM, INTERRUPT, IOERR, FULL, CANTOPEN, PROTOCOL
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	for _, token := range []string{"disk i/o error", "i/o error", "database or disk is full", "out of memory", "unable to open database"} {
		if strings.Contains(msg, token) {
			return true
		}
	}
	return false
}

func isRetryableSQLiteLockError(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		primaryCode := sqliteErr.Code() & 0xff
		return primaryCode == sqlitePrimaryBusy || primaryCode == sqlitePrimaryLocked
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "database is busy") || strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "sqlite_locked")
}
