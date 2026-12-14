package store

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

func normalizeSearchTimeBounds(opts *SearchOptions) error {
	since, err := normalizeSearchTimeBound(opts.Since, false)
	if err != nil {
		return err
	}
	until, err := normalizeSearchTimeBound(opts.Until, true)
	if err != nil {
		return err
	}
	if since != "" && until != "" && since >= until {
		return fmt.Errorf("invalid time range: since %q must be before until %q", opts.Since, opts.Until)
	}
	opts.Since, opts.Until = since, until
	return nil
}

func normalizeSearchTimeBound(value string, endExclusive bool) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	const layout = "2006-01-02 15:04:05"
	for _, candidate := range []string{layout, time.RFC3339, "2006-01-02"} {
		parsed, err := time.Parse(candidate, value)
		if err != nil {
			continue
		}
		if candidate == "2006-01-02" && endExclusive {
			parsed = parsed.Add(24 * time.Hour)
		}
		return parsed.UTC().Format(layout), nil
	}
	return "", fmt.Errorf("invalid time bound %q: use YYYY-MM-DD, YYYY-MM-DD HH:MM:SS or RFC3339", value)
}

// maxSearchOffset bounds pagination so a caller cannot force an unbounded
// scan; the UI pages 20 at a time and the CLI never sets an offset.
func maxSearchOffset(offset int) int {
	if offset < 0 {
		return 0
	}
	if offset > 10000 {
		return 10000
	}
	return offset
}

// ─── Search (FTS5) ───────────────────────────────────────────────────────────

func (s *Store) Search(query string, opts SearchOptions) ([]SearchResult, error) {
	results, err := s.search(query, opts)
	if err == nil && !opts.DeferRecallTracking {
		s.RecordSearchRecalls(results)
	}
	return results, err
}

func (s *Store) SearchPreview(query string, opts SearchOptions) ([]SearchResult, error) {
	opts.DeferRecallTracking = true
	opts.readOnlyProjection = true
	return s.search(query, opts)
}

func (s *Store) hasNonASCIIObservations() bool {
	if s.hasNonASCIISeen.Load() {
		return true
	}
	var exists int
	err := s.db.QueryRow(`
		SELECT 1 FROM observations
		WHERE deleted_at IS NULL AND archived_at IS NULL
			AND (length(CAST(title AS BLOB)) > length(title)
				OR length(CAST(content AS BLOB)) > length(content)
				OR length(CAST(ifnull(topic_key, '') AS BLOB)) > length(ifnull(topic_key, '')))
		LIMIT 1
	`).Scan(&exists)
	if err == nil && exists == 1 {
		// This cache is intentionally one-way: stale true values only trigger an
		// extra compatibility pass, while stale false values could miss recall.
		s.hasNonASCIISeen.Store(true)
		return true
	}
	return false
}

func (s *Store) search(query string, opts SearchOptions) ([]SearchResult, error) {
	rawQuery := query
	query = NormalizeSearchQuery(query)
	if strings.TrimSpace(query) == "" {
		return nil, ErrQueryRequired
	}
	if err := NormalizeSearchOptions(&opts); err != nil {
		return nil, err
	}
	opts.Project, _ = NormalizeProject(opts.Project)
	opts.Project = s.canonicalProjectOrRaw(opts.Project)
	if err := s.ValidateObservationType(opts.Type, opts.Project); err != nil {
		return nil, err
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > s.cfg.MaxSearchResults {
		limit = s.cfg.MaxSearchResults
	}
	queryChangedByNFKC := rawQuery != query
	if !opts.RawFTS && (containsCJK(query) || (queryChangedByNFKC && hasLiteralSearchTerms(rawQuery))) {
		return s.searchCJKRanked(rawQuery, opts, limit)
	}

	offset := maxSearchOffset(opts.Offset)
	supplementNFKC := !opts.RawFTS && hasLiteralSearchTerms(rawQuery) && s.hasNonASCIIObservations()
	fetchLimit := limit
	sqlOffset := offset
	if supplementNFKC && offset > 0 {
		fetchLimit = limit + offset
		sqlOffset = 0
	}

	var directResults []SearchResult
	if strings.Contains(query, "/") {
		tkSQL := `
			SELECT ` + observationSelectColumns + `
			FROM observations
			WHERE topic_key = ? AND deleted_at IS NULL AND archived_at IS NULL
		`
		tkArgs := []any{query}

		if opts.Type != "" {
			tkSQL += " AND type = ?"
			tkArgs = append(tkArgs, opts.Type)
		}
		tkSQL, tkArgs = appendSearchProjectScopeFilter(tkSQL, tkArgs, "", opts.Project, opts.Scope)
		tkSQL += memoryClassProfileClause(opts.Profile, "memory_class")
		if opts.Since != "" {
			tkSQL += " AND created_at >= ?"
			tkArgs = append(tkArgs, opts.Since)
		}
		if opts.Until != "" {
			tkSQL += " AND created_at < ?"
			tkArgs = append(tkArgs, opts.Until)
		}

		if opts.RootPath != "" {
			tkSQL += " AND (memory_path = ? OR memory_path LIKE ? ESCAPE '\\')"
			tkArgs = append(tkArgs, opts.RootPath, searchPathPattern(opts.RootPath))
		}
		if !opts.IncludeStale {
			tkSQL += " AND stale_at IS NULL AND summary_state != 'stale' AND " + validObservationSourcesSQL("observations")
		}
		tkSQL += " ORDER BY pinned DESC, last_recall_at DESC, created_at DESC, id DESC LIMIT ? OFFSET ?"
		tkArgs = append(tkArgs, fetchLimit, sqlOffset)

		tkRows, err := s.queryItHook(s.db, tkSQL, tkArgs...)
		if err == nil {
			defer tkRows.Close()
			for tkRows.Next() {
				var sr SearchResult
				if err := tkRows.Scan(
					&sr.ID, &sr.SyncID, &sr.SessionID, &sr.Type, &sr.MemoryClass,
					&sr.MemoryPath, &sr.Abstract, &sr.Overview, &sr.SummaryState, &sr.SummaryRevision, &sr.StaleAt, &sr.StaleReason,
					&sr.Title, &sr.Content,
					&sr.ToolName, &sr.Project, &sr.Scope, &sr.TopicKey, &sr.RevisionCount, &sr.DuplicateCount,
					&sr.LastSeenAt, &sr.ReviewAfter, &sr.RecallCount, &sr.LastRecallAt,
					&sr.Pinned, &sr.CreatedAt, &sr.UpdatedAt, &sr.DeletedAt, &sr.ArchivedAt,
				); err != nil {
					break
				}
				sr.Rank = -1000
				directResults = append(directResults, sr)
			}
		}
	}

	// Build FTS5 query: "all" (default) uses AND semantics; "any" uses OR for broader recall.
	// Explicit uppercase `OR` between non-empty clauses also executes disjunction
	// over per-clause AND expressions so queries like `PostgreSQL OR RS256` do not
	// silently degrade into AND. Explicit uppercase `NOT` excludes matching
	// documents rather than requiring the literal token "NOT".
	var ftsQuery string
	_, hasExplicitOR := splitExplicitORClauses(rawQuery)
	_, negClauses, hasExplicitNOT := splitExplicitNOTClauses(rawQuery)
	if opts.RawFTS {
		ftsQuery = query
	} else if hasExplicitNOT {
		ftsQuery = sanitizeFTSWithExplicitNOT(rawQuery, opts.MatchMode)
	} else if opts.MatchMode == "any" {
		ftsQuery = sanitizeFTSCandidates(rawQuery)
	} else if hasExplicitOR {
		ftsQuery = sanitizeFTSWithExplicitOR(rawQuery)
	} else {
		ftsQuery = sanitizeFTS(rawQuery)
	}
	if !opts.RawFTS && strings.TrimSpace(ftsQuery) == "" {
		// The query was only quotes and separators, so sanitising left nothing to
		// match. FTS5 rejects an empty expression as a syntax error; no lexical
		// match is the correct result for input that carries no terms.
		return nil, nil
	}

	// FTS must drive the join so ancestry checks run only for lexical matches.
	sqlQ := `
		SELECT o.id, ifnull(o.sync_id, '') as sync_id, o.session_id, o.type, o.memory_class,
		       ifnull(o.memory_path, ''), ifnull(o.abstract, ''), ifnull(o.overview, ''), o.summary_state, o.summary_revision, o.stale_at, o.stale_reason,
		       o.title, o.content, o.tool_name, o.project, o.scope, o.topic_key, o.revision_count, o.duplicate_count,
		       o.last_seen_at, o.review_after, o.recall_count, o.last_recall_at, o.pinned, o.created_at, o.updated_at, o.deleted_at, o.archived_at,
		       bm25(observations_fts,3.0,1.0,0.0,0.0,0.0,2.0)
		FROM observations_fts fts
		CROSS JOIN observations o ON o.id = fts.rowid
		WHERE observations_fts MATCH ? AND o.deleted_at IS NULL AND o.archived_at IS NULL
	`
	args := []any{ftsQuery}

	if opts.Type != "" {
		sqlQ += " AND o.type = ?"
		args = append(args, opts.Type)
	}

	sqlQ, args = appendSearchProjectScopeFilter(sqlQ, args, "o.", opts.Project, opts.Scope)
	sqlQ += memoryClassProfileClause(opts.Profile, "o.memory_class")
	if opts.Since != "" {
		sqlQ += " AND o.created_at >= ?"
		args = append(args, opts.Since)
	}
	if opts.Until != "" {
		sqlQ += " AND o.created_at < ?"
		args = append(args, opts.Until)
	}

	if opts.RootPath != "" {
		sqlQ += " AND (o.memory_path = ? OR o.memory_path LIKE ? ESCAPE '\\')"
		args = append(args, opts.RootPath, searchPathPattern(opts.RootPath))
	}
	if !opts.IncludeStale {
		sqlQ += " AND o.stale_at IS NULL AND o.summary_state != 'stale' AND " + validObservationSourcesSQL("o")
	}
	sqlLimit := fetchLimit
	if hasExplicitNOT && !opts.RawFTS && sqlLimit < s.cfg.MaxSearchResults {
		sqlLimit = s.cfg.MaxSearchResults
	}
	sqlQ += " ORDER BY bm25(observations_fts,3.0,1.0,0.0,0.0,0.0,2.0), o.pinned DESC, o.last_recall_at DESC, o.created_at DESC, o.id DESC LIMIT ? OFFSET ?"
	args = append(args, sqlLimit, sqlOffset)

	rows, err := s.queryItHook(s.db, sqlQ, args...)
	if err != nil {
		return nil, searchQueryError(err, opts.RawFTS)
	}
	defer rows.Close()

	var ftsResults []SearchResult
	for rows.Next() {
		var sr SearchResult
		if err := rows.Scan(
			&sr.ID, &sr.SyncID, &sr.SessionID, &sr.Type, &sr.MemoryClass,
			&sr.MemoryPath, &sr.Abstract, &sr.Overview, &sr.SummaryState, &sr.SummaryRevision, &sr.StaleAt, &sr.StaleReason,
			&sr.Title, &sr.Content,
			&sr.ToolName, &sr.Project, &sr.Scope, &sr.TopicKey, &sr.RevisionCount, &sr.DuplicateCount,
			&sr.LastSeenAt, &sr.ReviewAfter, &sr.RecallCount, &sr.LastRecallAt,
			&sr.Pinned, &sr.CreatedAt, &sr.UpdatedAt, &sr.DeletedAt, &sr.ArchivedAt,
			&sr.Rank,
		); err != nil {
			return nil, err
		}
		if hasExplicitNOT && !opts.RawFTS && matchesAnyExcludedClause(sr.Observation, negClauses) {
			continue
		}
		sr.ScoreSource = "fts5_bm25"
		ftsResults = append(ftsResults, sr)
	}
	if err := rows.Err(); err != nil {
		return nil, searchQueryError(err, opts.RawFTS)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	seen := make(map[int64]bool, len(directResults)+len(ftsResults))
	results := make([]SearchResult, 0, len(directResults)+len(ftsResults))
	for _, dr := range directResults {
		if !seen[dr.ID] {
			results = append(results, dr)
			seen[dr.ID] = true
		}
	}

	// Plain ASCII queries bypass observations_cjk_fts unless supplemented here;
	// rows with fullwidth ASCII or compatibility characters (e.g. ＡＰＩ, ㎡, ①)
	// are normalized in observations_cjk_fts, not SQLite's unicode61 main table.
	// Use observations_cjk_fts as the primary BM25 scale when present so ASCII
	// and NFKC rows are ranked on the same IDF corpus, then append unseen
	// observations_fts matches (e.g. type/project/scope column hits) without
	// letting cross-table IDF skew displace higher-ranked NFKC matches.
	if supplementNFKC {
		nfkcOpts := opts
		nfkcOpts.Offset = 0
		nfkcResults, err := s.searchCJKRanked(rawQuery, nfkcOpts, fetchLimit)
		if err != nil {
			return nil, err
		}
		worstNFKCRank := 0.0
		hasNFKCRank := false
		for _, nr := range nfkcResults {
			if !hasNFKCRank || nr.Rank > worstNFKCRank {
				worstNFKCRank = nr.Rank
				hasNFKCRank = true
			}
			if !seen[nr.ID] {
				results = append(results, nr)
				seen[nr.ID] = true
			}
		}
		for _, sr := range ftsResults {
			if seen[sr.ID] {
				continue
			}
			if hasNFKCRank && len(nfkcResults) >= fetchLimit && sr.Rank < worstNFKCRank {
				continue
			}
			if hasNFKCRank && sr.Rank < worstNFKCRank {
				sr.Rank = worstNFKCRank + 1e-6
			}
			results = append(results, sr)
			seen[sr.ID] = true
		}
	} else {
		for _, sr := range ftsResults {
			if !seen[sr.ID] {
				results = append(results, sr)
				seen[sr.ID] = true
			}
		}
	}

	if !opts.RawFTS && opts.MatchMode != "any" && !hasExplicitOR && !hasExplicitNOT && len(results) < fetchLimit {
		fallbackOpts := opts
		if supplementNFKC && offset > 0 {
			fallbackOpts.Offset = 0
		}
		fallback, err := s.searchSubstringFallback(query, fallbackOpts, fetchLimit-len(results), seen)
		if err != nil {
			return nil, fmt.Errorf("search substring fallback: %w", err)
		}
		results = append(results, fallback...)
	}

	orderSearchResultsByRecall(results)
	if supplementNFKC && offset > 0 {
		if offset >= len(results) {
			return nil, nil
		}
		results = results[offset:]
	}
	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

func searchQueryError(err error, raw bool) error {
	if raw && (strings.Contains(err.Error(), "fts5:") || strings.Contains(err.Error(), "unterminated string") || strings.Contains(err.Error(), "no such column:")) {
		return ErrInvalidQuery
	}
	return fmt.Errorf("search: %w", err)
}

// ─── Stats ───────────────────────────────────────────────────────────────────

// ProjectStats returns counts scoped to one project key/ID. It is the scoped
// counterpart of Stats() for operator surfaces that pin a project.
var privateTagRegex = regexp.MustCompile(`(?is)<private>.*?</private>`)

// stripPrivateTags removes all <private>...</private> content from a string.
// This ensures sensitive information (API keys, passwords, personal data)
// is never persisted to the memory database.
func stripPrivateTags(s string) string {
	result := privateTagRegex.ReplaceAllString(s, "[REDACTED]")
	// Clean up multiple consecutive [REDACTED] and excessive whitespace
	result = strings.TrimSpace(result)
	return result
}

// ─── Passive Capture ─────────────────────────────────────────────────────────

// PassiveCaptureParams holds the input for passive memory capture.
