package store

import (
	"context"
	"database/sql"
	"sync"
)

type cjkPreviewKey struct {
	project, scope, typ, profile, since, until, root string
	stale                                            bool
}

type cjkPreviewCache struct {
	mu               sync.Mutex
	index            *sql.DB
	connection       any
	version, changes int64
	key              cjkPreviewKey
}

// The snapshot and its invalidation counters belong to the same physical
// connection. data_version detects other connections, total_changes detects
// writes (including raw DB writes) on this one. A replacement connection never
// reuses the previous connection's counters. Only one filtered corpus is kept,
// preserving BM25 statistics and bounding cache growth across scopes.
func (s *Store) cjkPreviewIndex(tx *sql.Tx, connection any, opts SearchOptions) (*sql.DB, error) {
	var version, changes int64
	// Read data_version first inside the transaction. SQLite fixes the read
	// snapshot while reading this pragma; all corpus reads and counters below
	// therefore describe the same snapshot.
	if err := tx.QueryRow(`PRAGMA data_version`).Scan(&version); err != nil {
		return nil, err
	}
	var id int64
	if err := tx.QueryRow(`SELECT id FROM observations LIMIT 1`).Scan(&id); err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	if err := tx.QueryRow(`SELECT total_changes()`).Scan(&changes); err != nil {
		return nil, err
	}
	key := cjkPreviewKey{opts.Project, opts.Scope, opts.Type, opts.Profile, opts.Since, opts.Until, opts.RootPath, opts.IncludeStale}
	cache := &s.cjkPreview
	if cache.index != nil && cache.connection == connection && cache.version == version && cache.changes == changes && cache.key == key {
		return cache.index, nil
	}
	if cache.index != nil {
		cache.index.Close()
		cache.index = nil
	}
	index, err := buildCJKPreviewIndex(tx, opts)
	if err != nil {
		return nil, err
	}
	cache.index, cache.connection, cache.version, cache.changes, cache.key = index, connection, version, changes, key
	return index, nil
}

func buildCJKPreviewIndex(tx *sql.Tx, opts SearchOptions) (_ *sql.DB, err error) {
	index, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			index.Close()
		}
	}()
	index.SetMaxOpenConns(1)
	if _, err = index.Exec(`CREATE VIRTUAL TABLE documents USING fts5(title, content, topic_key);
 CREATE TABLE ordering(id INTEGER PRIMARY KEY, pinned INTEGER, last_recall_at TEXT, created_at TEXT)`); err != nil {
		return nil, err
	}
	indexTx, err := index.Begin()
	if err != nil {
		return nil, err
	}
	defer indexTx.Rollback()
	querySQL := `SELECT o.id, o.title, o.content, ifnull(o.topic_key,''), o.pinned, o.last_recall_at, o.created_at
		FROM observations o WHERE o.deleted_at IS NULL AND o.archived_at IS NULL`
	args := []any{}
	querySQL, args = appendSearchProjectScopeFilter(querySQL, args, "o.", opts.Project, opts.Scope)
	if opts.Type != "" {
		querySQL += " AND o.type=?"
		args = append(args, opts.Type)
	}
	querySQL += memoryClassProfileClause(opts.Profile, "o.memory_class")
	if !opts.IncludeStale {
		querySQL += " AND o.stale_at IS NULL AND o.summary_state != 'stale'"
	}
	if opts.Since != "" {
		querySQL += " AND o.created_at>=?"
		args = append(args, opts.Since)
	}
	if opts.Until != "" {
		querySQL += " AND o.created_at<?"
		args = append(args, opts.Until)
	}
	if opts.RootPath != "" {
		querySQL += " AND (o.memory_path=? OR o.memory_path LIKE ? ESCAPE '\\')"
		args = append(args, opts.RootPath, searchPathPattern(opts.RootPath))
	}
	rows, err := tx.Query(querySQL, args...)
	if err != nil {
		return nil, err
	}
	insertDocument, err := indexTx.Prepare("INSERT INTO documents(rowid,title,content,topic_key) VALUES(?,?,?,?)")
	if err != nil {
		rows.Close()
		return nil, err
	}
	defer insertDocument.Close()
	insertOrdering, err := indexTx.Prepare("INSERT INTO ordering VALUES(?,?,?,?)")
	if err != nil {
		rows.Close()
		return nil, err
	}
	defer insertOrdering.Close()
	for rows.Next() {
		var id int64
		var title, content, topic, created string
		var recalled *string
		var pinned bool
		if err := rows.Scan(&id, &title, &content, &topic, &pinned, &recalled, &created); err != nil {
			rows.Close()
			return nil, err
		}
		if _, err := insertDocument.Exec(id, cjkIndexText(title), cjkIndexText(content), cjkIndexText(topic)); err != nil {
			rows.Close()
			return nil, err
		}
		if _, err := insertOrdering.Exec(id, pinned, recalled, created); err != nil {
			rows.Close()
			return nil, err
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	if err := indexTx.Commit(); err != nil {
		return nil, err
	}
	return index, nil
}

func (s *Store) beginCJKPreview() (*sql.Conn, *sql.Tx, any, error) {
	conn, err := s.db.Conn(context.Background())
	if err != nil {
		return nil, nil, nil, err
	}
	var identity any
	// modernc sqlite uses a pointer connection; keep it alive in the cache so
	// its identity cannot be reused after database/sql replaces the connection.
	if err := conn.Raw(func(c any) error { identity = c; return nil }); err != nil {
		conn.Close()
		return nil, nil, nil, err
	}
	tx, err := conn.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		conn.Close()
		return nil, nil, nil, err
	}
	return conn, tx, identity, nil
}
