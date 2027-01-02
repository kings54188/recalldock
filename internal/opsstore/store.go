package opsstore

import (
	"context"
	"database/sql"
	"fmt"
	"sync/atomic"
)

func (s *Store) hasDeterministicSnapshotTable() bool {
	return atomic.LoadUint32(&s.hasDeterministicSnapshotsTable) != 0
}

func (s *Store) setHasDeterministicSnapshotTable(v bool) {
	if v {
		atomic.StoreUint32(&s.hasDeterministicSnapshotsTable, 1)
		return
	}
	atomic.StoreUint32(&s.hasDeterministicSnapshotsTable, 0)
}

type Store struct {
	db                             *sql.DB
	dir                            string
	ID                             string
	hasWriterColumn                bool
	hasDeterministicSnapshotsTable uint32
	ownsDB                         bool
	writer                         *Writer
}

// DataDirectory is the directory of this operations store.
func (s *Store) DataDirectory() string { return s.dir }

func (s *Store) Close() error {
	if !s.ownsDB {
		return nil
	}
	return s.db.Close()
}

type queryer interface{ QueryRow(string, ...any) *sql.Row }

type contextQueryer struct {
	ctx context.Context
	db  *sql.DB
}

func (q contextQueryer) QueryRow(query string, args ...any) *sql.Row {
	return q.db.QueryRowContext(q.ctx, query, args...)
}

func (s *Store) Doctor() (map[string]any, error) {
	var integrity string
	if err := s.db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil {
		return nil, err
	}
	if integrity != "ok" {
		return nil, fmt.Errorf("operations integrity check failed")
	}
	var tasks, checkpoints int
	if err := s.db.QueryRow("SELECT (SELECT count(*) FROM tasks),(SELECT count(*) FROM checkpoints)").Scan(&tasks, &checkpoints); err != nil {
		return nil, err
	}
	return map[string]any{"kind": "operations", "store_id": s.ID, "integrity": integrity, "tasks": tasks, "checkpoints": checkpoints}, nil
}
