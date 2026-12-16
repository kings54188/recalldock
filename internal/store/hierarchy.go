package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"sort"
	"strings"
)

type memoryNodeSource struct {
	Path            string
	Title           string
	Content         string
	Abstract        string
	Overview        string
	RevisionCount   int
	SummaryRevision int
	SummaryState    string
}

type memoryNodeAggregate struct {
	abstracts       []string
	overviews       []string
	contentRevision int
	summaryRevision int
	summaryState    string
}

// ListMemoryNodes returns the active, deterministic virtual hierarchy for a
// project and scope. Nodes are a rebuildable index derived from observations.
func (s *Store) ListMemoryNodes(project, scope string) ([]MemoryNode, error) {
	project, _ = NormalizeProject(project)
	scope = normalizeScope(scope)
	rows, err := s.queryItHook(s.db, `
		SELECT sync_id, project, scope, path, ifnull(parent_path, ''),
		       ifnull(abstract, ''), ifnull(overview, ''), content_revision,
		       summary_revision, summary_state, created_at, updated_at, deleted_at
		FROM memory_nodes
		WHERE project = ? AND scope = ? AND deleted_at IS NULL
		ORDER BY path ASC`, project, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var nodes []MemoryNode
	for rows.Next() {
		var node MemoryNode
		if err := rows.Scan(
			&node.SyncID, &node.Project, &node.Scope, &node.Path, &node.ParentPath,
			&node.Abstract, &node.Overview, &node.ContentRevision, &node.SummaryRevision,
			&node.SummaryState, &node.CreatedAt, &node.UpdatedAt, &node.DeletedAt,
		); err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	return nodes, rows.Err()
}

func (s *Store) rebuildAllMemoryNodes() error {
	rows, err := s.queryItHook(s.db, `
		SELECT project, scope FROM (
			SELECT DISTINCT ifnull(project, '') AS project, scope
			FROM observations
			WHERE trim(ifnull(memory_path, '')) != ''
			UNION
			SELECT DISTINCT project, scope FROM memory_nodes WHERE deleted_at IS NULL
		)
		ORDER BY project, scope`)
	if err != nil {
		return err
	}
	type projectScope struct{ project, scope string }
	var pairs []projectScope
	for rows.Next() {
		var pair projectScope
		if err := rows.Scan(&pair.project, &pair.scope); err != nil {
			return closeRowsWithError(rows, err)
		}
		pairs = append(pairs, pair)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return s.withTx(func(tx *sql.Tx) error {
		for _, pair := range pairs {
			if err := s.rebuildMemoryNodesTx(tx, pair.project, pair.scope); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) rebuildMemoryNodesTx(tx *sql.Tx, project, scope string) error {
	project, _ = NormalizeProject(project)
	scope = normalizeScope(scope)
	rows, err := s.queryItHook(tx, `
		SELECT memory_path, title, content, ifnull(abstract, ''), ifnull(overview, ''),
		       revision_count, summary_revision, summary_state
		FROM observations
		WHERE ifnull(project, '') = ? AND scope = ? AND deleted_at IS NULL AND archived_at IS NULL
		  AND trim(ifnull(memory_path, '')) != ''
		ORDER BY memory_path ASC, id ASC`, project, scope)
	if err != nil {
		return err
	}
	var sources []memoryNodeSource
	for rows.Next() {
		var source memoryNodeSource
		if err := rows.Scan(
			&source.Path, &source.Title, &source.Content, &source.Abstract, &source.Overview,
			&source.RevisionCount, &source.SummaryRevision, &source.SummaryState,
		); err != nil {
			return closeRowsWithError(rows, err)
		}
		sources = append(sources, source)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	aggregates := make(map[string]*memoryNodeAggregate)
	for _, source := range sources {
		parts := strings.Split(source.Path, "/")
		for depth := 1; depth <= len(parts); depth++ {
			path := strings.Join(parts[:depth], "/")
			agg := aggregates[path]
			if agg == nil {
				agg = &memoryNodeAggregate{summaryState: SummaryStateFresh}
				aggregates[path] = agg
			}
			abstract := strings.TrimSpace(source.Abstract)
			if abstract == "" {
				abstract = source.Title
			}
			overview := strings.TrimSpace(source.Overview)
			if overview == "" {
				overview = truncate(source.Content, 300)
			}
			agg.abstracts = appendUniqueBounded(agg.abstracts, abstract, 8)
			agg.overviews = appendUniqueBounded(agg.overviews, overview, 8)
			agg.contentRevision = maxInt(agg.contentRevision, source.RevisionCount)
			agg.summaryRevision = maxInt(agg.summaryRevision, source.SummaryRevision)
			switch source.SummaryState {
			case SummaryStateStale:
				agg.summaryState = SummaryStateStale
			case SummaryStateMissing:
				if agg.summaryState != SummaryStateStale {
					agg.summaryState = SummaryStateMissing
				}
			}
		}
	}

	if _, err := s.execHook(tx, `
		UPDATE memory_nodes
		SET deleted_at = datetime('now'), updated_at = datetime('now')
		WHERE project = ? AND scope = ? AND deleted_at IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM observations o
			WHERE ifnull(o.project, '') = memory_nodes.project AND o.scope = memory_nodes.scope
			  AND o.deleted_at IS NULL AND o.archived_at IS NULL
			  AND (o.memory_path = memory_nodes.path
			       OR substr(o.memory_path, 1, length(memory_nodes.path) + 1) = memory_nodes.path || '/')
		  )`, project, scope); err != nil {
		return err
	}
	paths := make([]string, 0, len(aggregates))
	for path := range aggregates {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		agg := aggregates[path]
		parentPath := ""
		if index := strings.LastIndex(path, "/"); index >= 0 {
			parentPath = path[:index]
		}
		if _, err := s.execHook(tx, `
			INSERT INTO memory_nodes (
				sync_id, project, scope, path, parent_path, abstract, overview,
				content_revision, summary_revision, summary_state, updated_at, deleted_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, datetime('now'), NULL)
			ON CONFLICT(project, scope, path) DO UPDATE SET
				sync_id = excluded.sync_id,
				parent_path = excluded.parent_path,
				abstract = excluded.abstract,
				overview = excluded.overview,
				content_revision = excluded.content_revision,
				summary_revision = excluded.summary_revision,
				summary_state = excluded.summary_state,
				updated_at = datetime('now'),
				deleted_at = NULL
			WHERE memory_nodes.sync_id IS NOT excluded.sync_id
			   OR memory_nodes.parent_path IS NOT excluded.parent_path
			   OR memory_nodes.abstract IS NOT excluded.abstract
			   OR memory_nodes.overview IS NOT excluded.overview
			   OR memory_nodes.content_revision IS NOT excluded.content_revision
			   OR memory_nodes.summary_revision IS NOT excluded.summary_revision
			   OR memory_nodes.summary_state IS NOT excluded.summary_state
			   OR memory_nodes.deleted_at IS NOT NULL`,
			nodeSyncID(project, scope, path), project, scope, path, nullableString(parentPath),
			truncate(strings.Join(agg.abstracts, " | "), 1000),
			truncate(strings.Join(agg.overviews, "\n"), 4000),
			agg.contentRevision, agg.summaryRevision, agg.summaryState,
		); err != nil {
			return err
		}
	}
	return nil
}

func appendUniqueBounded(values []string, value string, limit int) []string {
	value = strings.TrimSpace(value)
	if value == "" || len(values) >= limit {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func nodeSyncID(project, scope, path string) string {
	sum := sha256.Sum256([]byte(project + "\x00" + scope + "\x00" + path))
	return "node-" + hex.EncodeToString(sum[:16])
}
