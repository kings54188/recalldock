package opsstore

import (
	"context"
	"database/sql"
	"fmt"
)

type Store struct {
	db                             *sql.DB
	dir                            string
	ID                             string
	hasWriterColumn                bool
	hasDeterministicSnapshotsTable bool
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
