package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// cjkIndexMetadataKey tracks the active CJK FTS tokenization version.
// Bumping this key triggers an automatic one-time reindex of existing rows.
const cjkIndexMetadataKey = "cjk_bm25_v3"

// Synchronize dirty IDs and query the projection within one database snapshot.
func (s *Store) syncCJKIndex(tx *sql.Tx) error {
	_, err := s.execHook(tx, `
		CREATE VIRTUAL TABLE IF NOT EXISTS observations_cjk_fts USING fts5(title, content, topic_key);
		CREATE TABLE IF NOT EXISTS observations_cjk_dirty (id INTEGER PRIMARY KEY);
		CREATE TRIGGER IF NOT EXISTS obs_cjk_insert AFTER INSERT ON observations BEGIN
			INSERT OR IGNORE INTO observations_cjk_dirty VALUES (new.id);
		END;
		CREATE TRIGGER IF NOT EXISTS obs_cjk_update AFTER UPDATE OF title, content, topic_key, deleted_at, archived_at ON observations BEGIN
			INSERT OR IGNORE INTO observations_cjk_dirty VALUES (new.id);
		END;
		CREATE TRIGGER IF NOT EXISTS obs_cjk_delete AFTER DELETE ON observations BEGIN
			INSERT OR IGNORE INTO observations_cjk_dirty VALUES (old.id);
		END;
	`)
	if err != nil {
		return err
	}
	marker, err := s.execHook(tx, `INSERT OR IGNORE INTO store_metadata(key, value) VALUES (?, 'ready')`, cjkIndexMetadataKey)
	if err != nil {
		return err
	}
	if n, err := marker.RowsAffected(); err != nil {
		return err
	} else if n > 0 {
		if _, err := s.execHook(tx, `INSERT OR IGNORE INTO observations_cjk_dirty SELECT id FROM observations`); err != nil {
			return err
		}
	}
	rows, err := s.queryItHook(tx, `SELECT d.id, ifnull(o.title,''), ifnull(o.content,''), ifnull(o.topic_key,''),
		o.id IS NOT NULL AND o.deleted_at IS NULL AND o.archived_at IS NULL
		FROM observations_cjk_dirty d LEFT JOIN observations o ON o.id=d.id`)
	if err != nil {
		return err
	}
	type document struct {
		id                    int64
		title, content, topic string
		active                bool
	}
	var batch []document
	for rows.Next() {
		var d document
		if err := rows.Scan(&d.id, &d.title, &d.content, &d.topic, &d.active); err != nil {
			rows.Close()
			return err
		}
		batch = append(batch, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, d := range batch {
		if _, err := s.execHook(tx, `DELETE FROM observations_cjk_fts WHERE rowid=?`, d.id); err != nil {
			return err
		}
		if d.active {
			if _, err := s.execHook(tx, `INSERT INTO observations_cjk_fts(rowid,title,content,topic_key) VALUES(?,?,?,?)`,
				d.id, cjkIndexText(d.title), cjkIndexText(d.content), cjkIndexText(d.topic)); err != nil {
				return err
			}
		}
		if _, err := s.execHook(tx, `DELETE FROM observations_cjk_dirty WHERE id=?`, d.id); err != nil {
			return err
		}
	}
	return nil
}

func cjkIndexText(value string) string {
	lower := normalizeSearchText(value)
	var out strings.Builder
	out.Grow(len(lower) * 2)
	var hanBuf [32]rune
	han := hanBuf[:0]
	asciiStart := -1

	flushASCII := func(end int) {
		if asciiStart >= 0 {
			out.WriteString(lower[asciiStart:end])
			out.WriteByte(' ')
			asciiStart = -1
		}
	}
	flushHan := func() {
		if len(han) == 0 {
			return
		}
		for _, r := range han {
			out.WriteRune(r)
			out.WriteByte(' ')
		}
		if len(han) <= 2 {
			for _, r := range han {
				out.WriteRune(r)
			}
			out.WriteByte(' ')
		}
		for n := 2; n <= 3; n++ {
			for i := 0; i+n <= len(han); i++ {
				for _, r := range han[i : i+n] {
					out.WriteRune(r)
				}
				out.WriteByte(' ')
			}
		}
		han = han[:0]
	}

	for i, r := range lower {
		if r < utf8.RuneSelf {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				if len(han) > 0 {
					flushHan()
				}
				if asciiStart < 0 {
					asciiStart = i
				}
			} else {
				flushASCII(i)
				flushHan()
			}
			continue
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flushASCII(i)
			flushHan()
			continue
		}
		if isCJKRune(r) {
			flushASCII(i)
			han = append(han, r)
		} else {
			if len(han) > 0 {
				flushHan()
			}
			if asciiStart < 0 {
				asciiStart = i
			}
		}
	}
	flushASCII(len(lower))
	flushHan()
	return out.String()
}

// englishStopWords are high-frequency function words that carry no retrieval
// signal on their own. They are dropped from query terms because a natural
// question such as "what is our session token cache ttl" was being ANDed as
// seven required terms, including "what", "is" and "our" — which appear nowhere
// in the stored decision, so the correct memory scored no match at all.
//
// The list is deliberately small and closed. It covers the words that appear in
// questions and connectives but essentially never distinguish one memory from
// another; it is not a general natural-language stemmer, and adding domain words
// here would start suppressing real signal.
var englishStopWords = map[string]bool{
	"a": true, "an": true, "the": true,
	"is": true, "are": true, "was": true, "were": true, "be": true, "been": true, "being": true,
	"do": true, "does": true, "did": true, "done": true,
	"what": true, "which": true, "who": true, "whom": true, "whose": true,
	"when": true, "where": true, "why": true, "how": true,
	"i": true, "we": true, "you": true, "our": true, "my": true, "your": true, "their": true,
	"it": true, "its": true, "this": true, "that": true, "these": true, "those": true,
	"and": true, "or": true, "but": true, "if": true, "then": true, "than": true,
	"of": true, "to": true, "in": true, "on": true, "at": true, "by": true,
	"for": true, "with": true, "from": true, "as": true, "about": true,
	"can": true, "could": true, "should": true, "would": true, "will": true,
	"please": true, "tell": true, "me": true, "us": true,
}

func literalQueryTerms(query string) (terms, ignored []string) {
	normalized := normalizeSearchText(query)
	var seen map[string]struct{}
	runStart := -1
	cjk := false
	hasTerm := func(term string) bool {
		if seen != nil {
			_, ok := seen[term]
			return ok
		}
		for _, t := range terms {
			if t == term {
				return true
			}
		}
		for _, t := range ignored {
			if t == term {
				return true
			}
		}
		return false
	}
	markSeen := func(term string) {
		if seen != nil {
			seen[term] = struct{}{}
			return
		}
		if len(terms)+len(ignored) >= 8 {
			seen = make(map[string]struct{}, 16)
			for _, t := range terms {
				seen[t] = struct{}{}
			}
			for _, t := range ignored {
				seen[t] = struct{}{}
			}
			seen[term] = struct{}{}
		}
	}
	flush := func(end int) {
		if runStart < 0 {
			return
		}
		term := normalized[runStart:end]
		runStart = -1
		if hasTerm(term) {
			return
		}
		markSeen(term)
		switch term {
		case "的", "了", "是", "在", "不", "和":
			ignored = append(ignored, term)
		default:
			if !cjk && englishStopWords[term] {
				// Reported as ignored rather than silently dropped, so a caller
				// can see which words the query was reduced to.
				ignored = append(ignored, term)
				return
			}
			terms = append(terms, term)
		}
	}
	for i, r := range normalized {
		if r < utf8.RuneSelf {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				if runStart >= 0 && cjk {
					flush(i)
				}
				cjk = false
				if runStart < 0 {
					runStart = i
				}
			} else {
				flush(i)
			}
			continue
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush(i)
			continue
		}
		isCJK := isCJKRune(r)
		if runStart >= 0 && isCJK != cjk {
			flush(i)
		}
		cjk = isCJK
		if runStart < 0 {
			runStart = i
		}
	}
	flush(len(normalized))
	return terms, ignored
}

func literalQueryGroups(query string) [][]string {
	var groups [][]string
	for _, fragment := range strings.Fields(query) {
		terms, _ := literalQueryTerms(fragment)
		if len(terms) > 0 {
			groups = append(groups, terms)
		}
	}
	return groups
}

func matchesQueryGroups(text string, groups [][]string, mode string) bool {
	for _, group := range groups {
		matched := true
		for _, term := range group {
			if !containsSearchTerm(text, term) {
				matched = false
				break
			}
		}
		if mode == "any" && matched {
			return true
		}
		if mode != "any" && !matched {
			return false
		}
	}
	return mode != "any" && len(groups) > 0
}

func cjkSearchExpressionForQuery(query, matchMode string) string {
	if pos, negs, ok := splitExplicitNOTClauses(query); ok {
		posExpr := cjkPositiveExpressionForQuery(pos, matchMode)
		if posExpr == "" {
			return ""
		}
		expr := posExpr
		for _, neg := range negs {
			negTerms, _ := literalQueryTerms(neg)
			if len(negTerms) == 0 || hasSingleCJKTerm(negTerms) {
				continue
			}
			negExpr := cjkPositiveExpressionForQuery(neg, "all")
			if negExpr != "" {
				expr = "(" + expr + ") NOT (" + negExpr + ")"
			}
		}
		return expr
	}
	return cjkPositiveExpressionForQuery(query, matchMode)
}

func cjkPositiveExpressionForQuery(query, matchMode string) string {
	if matchMode != "any" {
		if clauses, ok := splitExplicitORClauses(query); ok {
			parts := make([]string, 0, len(clauses))
			for _, clause := range clauses {
				groups := literalQueryGroups(clause)
				if len(groups) == 0 {
					continue
				}
				parts = append(parts, "("+cjkSearchExpression(groups, "all")+")")
			}
			if len(parts) > 0 {
				return strings.Join(parts, " OR ")
			}
		}
	}
	return cjkSearchExpression(literalQueryGroups(query), matchMode)
}

func matchesAnyExcludedClause(obs Observation, negs []string) bool {
	if len(negs) == 0 {
		return false
	}
	haystack := normalizeSearchText(obs.Title + "\n" + obs.Content + "\n" + obs.Abstract + "\n" + obs.Overview + "\n" + obs.MemoryPath + "\n" + derefString(obs.TopicKey))
	for _, neg := range negs {
		for _, groups := range cjkFallbackClauses(neg, "all") {
			if matchesQueryGroups(haystack, groups, "all") {
				return true
			}
		}
	}
	return false
}

func cjkSearchExpression(groups [][]string, matchMode string) string {
	alternatives := make([]string, 0, len(groups))
	for _, group := range groups {
		parts := make([]string, 0, len(group))
		for _, term := range group {
			parts = append(parts, cjkTermExpression(term))
		}
		// A group is one whitespace-delimited fragment of the query, so its terms
		// must all match.
		alternatives = append(alternatives, "("+strings.Join(parts, " AND ")+")")
	}
	joiner := " AND "
	if matchMode == "any" {
		joiner = " OR "
	}
	return strings.Join(alternatives, joiner)
}

// cjkTermExpression turns one query term into an FTS expression.
//
// The CJK index (see cjkIndexText) stores every 2- and 3-gram of each
// contiguous Han run, and runs are split at punctuation and at script changes.
// A query term that spans such a break therefore cannot be matched as one
// continuous sequence: 数据库，备份 in the stored text indexes 数据/据库/数据库
// and 备份, but never the crossing pair 库备. Requiring the whole bigram chain
// then fails while either word alone matches, which is a real retrieval failure
// for natural compounds.
//
// So for runs longer than two characters the expression is: all boundary grams
// required, interior grams as alternatives. Short runs keep the strict
// conjunctive form, so precision for ordinary two-character words is unchanged.
func cjkTermExpression(term string) string {
	runes := []rune(term)
	if !containsCJK(term) || len(runes) <= 2 {
		return `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
	}
	grams := make([]string, 0, len(runes)-1)
	for i := 0; i+2 <= len(runes); i++ {
		grams = append(grams, string(runes[i:i+2]))
	}
	if len(grams) <= 2 {
		return `(` + strings.Join(quotedPhrases(grams), " AND ") + `)`
	}
	interior := grams[1 : len(grams)-1]
	parts := []string{
		`"` + strings.ReplaceAll(grams[0], `"`, `""`) + `"`,
		`(` + strings.Join(quotedPhrases(interior), " OR ") + `)`,
		`"` + strings.ReplaceAll(grams[len(grams)-1], `"`, `""`) + `"`,
	}
	return `(` + strings.Join(parts, " AND ") + `)`
}

func (s *Store) searchCJKPreview(query string, opts SearchOptions, limit int) ([]SearchResult, error) {
	s.cjkPreview.mu.Lock()
	defer s.cjkPreview.mu.Unlock()
	conn, tx, identity, err := s.beginCJKPreview()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	defer tx.Rollback()
	index, err := s.cjkPreviewIndex(tx, identity, opts)
	if err != nil {
		return nil, err
	}
	posQuery, negClauses, hasExplicitNOT := splitExplicitNOTClauses(query)
	effectiveQuery := query
	if hasExplicitNOT {
		effectiveQuery = posQuery
	}
	candidateLimit := limit
	if (!opts.IncludeStale || hasExplicitNOT) && candidateLimit < s.cfg.MaxSearchResults {
		candidateLimit = s.cfg.MaxSearchResults
	}
	matchExpr := cjkSearchExpressionForQuery(query, opts.MatchMode)
	if strings.TrimSpace(matchExpr) == "" {
		return nil, nil
	}
	normalizedTopic := cjkIndexText(effectiveQuery)
	ranked, err := index.Query(`SELECT d.rowid, bm25(documents,3.0,1.0,2.0) FROM documents d
		JOIN ordering o ON o.id=d.rowid WHERE documents MATCH ?
		ORDER BY (? != '' AND d.topic_key=?) DESC, bm25(documents,3.0,1.0,2.0), o.pinned DESC, o.last_recall_at DESC, o.created_at DESC, o.id DESC LIMIT ? OFFSET ?`, matchExpr, normalizedTopic, normalizedTopic, candidateLimit, maxSearchOffset(opts.Offset))
	if err != nil {
		return nil, err
	}
	defer ranked.Close()
	type previewHit struct {
		id   int64
		rank float64
	}
	hits := make([]previewHit, 0, limit)
	for ranked.Next() {
		var h previewHit
		if err := ranked.Scan(&h.id, &h.rank); err != nil {
			return nil, err
		}
		hits = append(hits, h)
	}
	if err := ranked.Err(); err != nil {
		return nil, err
	}
	if err := ranked.Close(); err != nil {
		return nil, err
	}

	var results []SearchResult
	if len(hits) > 0 {
		placeholders := make([]string, len(hits))
		idArgs := make([]any, len(hits))
		for i, h := range hits {
			placeholders[i] = "?"
			idArgs[i] = h.id
		}
		batchSQL := `SELECT ` + observationSelectColumns + ` FROM observations o WHERE o.id IN (` + strings.Join(placeholders, ",") + `)`
		if !opts.IncludeStale {
			batchSQL += " AND " + validObservationSourcesSQL("o")
		}
		obsRows, err := tx.Query(batchSQL, idArgs...)
		if err != nil {
			return nil, err
		}
		byID := make(map[int64]Observation, len(hits))
		for obsRows.Next() {
			r, err := scanSearchObservation(obsRows)
			if err != nil {
				obsRows.Close()
				return nil, err
			}
			byID[r.ID] = r.Observation
		}
		if err := obsRows.Err(); err != nil {
			obsRows.Close()
			return nil, err
		}
		if err := obsRows.Close(); err != nil {
			return nil, err
		}

		results = make([]SearchResult, 0, min(len(hits), limit))
		for _, h := range hits {
			obs, ok := byID[h.id]
			if !ok {
				continue
			}
			if hasExplicitNOT && matchesAnyExcludedClause(obs, negClauses) {
				continue
			}
			rank := h.rank
			if topicKeyExactMatch(obs.TopicKey, effectiveQuery) {
				rank = -1000
			}
			results = append(results, SearchResult{Observation: obs, Rank: rank, ScoreSource: "fts5_bm25"})
			if len(results) == limit {
				break
			}
		}
	}
	if len(results) < limit {
		terms, _ := literalQueryTerms(effectiveQuery)
		if hasSingleCJKTerm(terms) {
			return s.searchSingleCJKIndexedSupplementTx(tx, index, effectiveQuery, negClauses, opts, limit, results)
		}
	}
	return results, nil
}

func (s *Store) cjkIndexReadyWithoutWrite() bool {
	var hasTable, hasVersion, hasDirty int
	if err := s.db.QueryRow(`SELECT
		EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='observations_cjk_fts'),
		EXISTS(SELECT 1 FROM store_metadata WHERE key=?),
		EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='observations_cjk_dirty')`,
		cjkIndexMetadataKey,
	).Scan(&hasTable, &hasVersion, &hasDirty); err != nil || hasTable == 0 || hasVersion == 0 || hasDirty == 0 {
		return false
	}
	var dirty int
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM observations_cjk_dirty LIMIT 1)`).Scan(&dirty); err != nil {
		return false
	}
	return dirty == 0
}

func (s *Store) queryCJKIndexTx(tx *sql.Tx, query, effectiveQuery string, negClauses []string, hasExplicitNOT bool, terms []string, opts SearchOptions, limit int) ([]SearchResult, error) {
	matchExpr := cjkSearchExpressionForQuery(query, opts.MatchMode)
	if strings.TrimSpace(matchExpr) == "" {
		return nil, nil
	}
	sqlLimit := limit
	if hasExplicitNOT && sqlLimit < s.cfg.MaxSearchResults {
		sqlLimit = s.cfg.MaxSearchResults
	}
	sqlQ := `SELECT ` + observationSelectColumns + `, f.cjk_rank
		FROM (
			SELECT rowid AS fts_id, bm25(observations_cjk_fts,3.0,1.0,2.0) AS cjk_rank, topic_key AS fts_topic_key
			FROM observations_cjk_fts WHERE observations_cjk_fts MATCH ?
		) f CROSS JOIN observations o ON o.id=f.fts_id
		WHERE o.deleted_at IS NULL AND o.archived_at IS NULL`
	args := []any{matchExpr}
	sqlQ, args = appendSearchProjectScopeFilter(sqlQ, args, "o.", opts.Project, opts.Scope)
	if opts.Type != "" {
		sqlQ += " AND o.type=?"
		args = append(args, opts.Type)
	}
	sqlQ += memoryClassProfileClause(opts.Profile, "o.memory_class")
	if opts.Since != "" {
		sqlQ += " AND o.created_at>=?"
		args = append(args, opts.Since)
	}
	if opts.Until != "" {
		sqlQ += " AND o.created_at<?"
		args = append(args, opts.Until)
	}
	if opts.RootPath != "" {
		sqlQ += " AND (o.memory_path=? OR o.memory_path LIKE ? ESCAPE '\\')"
		args = append(args, opts.RootPath, searchPathPattern(opts.RootPath))
	}
	if !opts.IncludeStale {
		sqlQ += " AND o.stale_at IS NULL AND o.summary_state != 'stale' AND " + validObservationSourcesSQL("o")
	}
	normalizedTopic := cjkIndexText(effectiveQuery)
	sqlQ += " ORDER BY (o.topic_key=? OR (? != '' AND f.fts_topic_key=?)) DESC, f.cjk_rank, o.pinned DESC, o.last_recall_at DESC, o.created_at DESC, o.id DESC LIMIT ? OFFSET ?"
	args = append(args, effectiveQuery, normalizedTopic, normalizedTopic, sqlLimit, maxSearchOffset(opts.Offset))
	rows, err := s.queryItHook(tx, sqlQ, args...)
	if err != nil {
		return nil, err
	}
	var results []SearchResult
	for rows.Next() {
		var rank float64
		r, err := scanSearchObservation(rows, &rank)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if hasExplicitNOT && matchesAnyExcludedClause(r.Observation, negClauses) {
			continue
		}
		r.Rank = rank
		r.ScoreSource = "fts5_bm25"
		if topicKeyExactMatch(r.TopicKey, effectiveQuery) {
			r.Rank = -1000
		}
		results = append(results, r)
		if len(results) == limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(results) < limit && hasSingleCJKTerm(terms) {
		results, err = s.searchSingleCJKIndexedSupplementTx(tx, nil, effectiveQuery, negClauses, opts, limit, results)
		if err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (s *Store) searchCJKRanked(query string, opts SearchOptions, limit int) ([]SearchResult, error) {
	posQuery, negClauses, hasExplicitNOT := splitExplicitNOTClauses(query)
	effectiveQuery := query
	if hasExplicitNOT {
		effectiveQuery = posQuery
	}
	terms, ignored := literalQueryTerms(effectiveQuery)
	if len(terms) == 0 {
		if len(ignored) > 0 {
			return nil, ErrQueryHasNoTerms
		}
		return nil, nil
	}
	if s.cjkIndexReadyWithoutWrite() {
		roTx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
		if err == nil {
			var dirty int
			if roErr := roTx.QueryRow(`SELECT EXISTS(SELECT 1 FROM observations_cjk_dirty LIMIT 1)`).Scan(&dirty); roErr == nil && dirty == 0 {
				results, qErr := s.queryCJKIndexTx(roTx, query, effectiveQuery, negClauses, hasExplicitNOT, terms, opts, limit)
				_ = roTx.Rollback()
				if qErr == nil {
					return results, nil
				}
				return nil, qErr
			}
			_ = roTx.Rollback()
		}
	}
	if opts.readOnlyProjection || s.cfg.ReadOnly {
		return s.searchCJKPreview(query, opts, limit)
	}
	tx, err := s.beginTxHook()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Acquire the writer before reading dirty IDs to avoid a read-to-write upgrade.
	if _, err := s.execHook(tx, `UPDATE store_metadata SET value=value WHERE key=?`, cjkIndexMetadataKey); err != nil {
		return nil, err
	}
	if err := s.syncCJKIndex(tx); err != nil {
		return nil, err
	}
	results, err := s.queryCJKIndexTx(tx, query, effectiveQuery, negClauses, hasExplicitNOT, terms, opts, limit)
	if err != nil {
		return nil, err
	}
	if err := s.commitHook(tx); err != nil {
		return nil, err
	}
	return results, nil
}

func hasSingleCJKTerm(terms []string) bool {
	for _, term := range terms {
		if containsCJK(term) && len([]rune(term)) == 1 {
			return true
		}
	}
	return false
}

// cjkFallbackClauses normalizes a query into OR-of-AND term groups so
// single-Han fallback honors default AND, match_mode=any, and explicit OR.
func cjkFallbackClauses(query, matchMode string) [][][]string {
	if matchMode == "any" {
		groups := literalQueryGroups(query)
		clauses := make([][][]string, 0, len(groups))
		for _, g := range groups {
			if len(g) > 0 {
				clauses = append(clauses, [][]string{g})
			}
		}
		return clauses
	}
	if rawClauses, ok := splitExplicitORClauses(query); ok {
		clauses := make([][][]string, 0, len(rawClauses))
		for _, raw := range rawClauses {
			if groups := literalQueryGroups(raw); len(groups) > 0 {
				clauses = append(clauses, groups)
			}
		}
		if len(clauses) > 0 {
			return clauses
		}
	}
	if groups := literalQueryGroups(query); len(groups) > 0 {
		return [][][]string{groups}
	}
	return nil
}

// Restrict each OR branch by one necessary indexed CJK character. Other
// literal terms retain their original substring prefilter: for example é can
// match inside Café, and ASCII substring false positives affect the historical
// bounded candidate ordering. An OR branch without a CJK anchor needs the
// original compatibility candidate set; pure single-character queries always
// use the inverted index.
func singleCJKSupplementExpression(clauses [][][]string) string {
	var parts []string
	for _, clause := range clauses {
		anchor := ""
		for _, group := range clause {
			for _, term := range group {
				for _, r := range term {
					if isCJKRune(r) {
						anchor = cjkTermExpression(string(r))
						break
					}
				}
				if anchor != "" {
					break
				}
			}
			if anchor != "" {
				break
			}
		}
		if anchor == "" {
			return ""
		}
		parts = append(parts, anchor)
	}
	return strings.Join(parts, " OR ")
}

// searchSingleCJKIndexedSupplementTx fills candidates rejected by NOT/source
// checks using the existing unigram FTS projection. The exact substring filter
// and bounded ranking stay unchanged, but only inverted-index hits reach them.
func (s *Store) searchSingleCJKIndexedSupplementTx(tx *sql.Tx, previewIndex *sql.DB, query string, negClauses []string, opts SearchOptions, limit int, existing []SearchResult) ([]SearchResult, error) {
	remaining := limit - len(existing)
	if remaining <= 0 {
		return existing, nil
	}
	clauses := cjkFallbackClauses(query, opts.MatchMode)
	if len(clauses) == 0 {
		return existing, nil
	}

	candidateSQL := "SELECT rowid FROM observations_cjk_fts WHERE observations_cjk_fts MATCH ?"
	candidateArg := any(singleCJKSupplementExpression(clauses))
	if previewIndex != nil && candidateArg != "" {
		rows, err := previewIndex.Query("SELECT rowid FROM documents WHERE documents MATCH ?", candidateArg)
		if err != nil {
			return nil, err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return existing, nil
		}
		data, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		candidateSQL, candidateArg = "SELECT value FROM json_each(?)", string(data)
	}
	haystack := `lower(o.title || char(10) || o.content || char(10) || ifnull(o.topic_key, ''))`
	clauseSQL := make([]string, 0, len(clauses))
	args := []any{}
	candidateFilter := ""
	if candidateArg != "" {
		candidateFilter = "o.id IN (" + candidateSQL + ") AND "
		args = append(args, candidateArg)
	}
	uniqueTerms := make([]string, 0, maxSubstringFallbackCandidates)
	seenTerm := make(map[string]struct{}, maxSubstringFallbackCandidates)

	for _, clause := range clauses {
		termParts := make([]string, 0, len(clause))
		for _, group := range clause {
			for _, term := range group {
				termParts = append(termParts, `instr(`+haystack+`, lower(?)) > 0`)
				args = append(args, term)
				if _, ok := seenTerm[term]; !ok && len(uniqueTerms) < maxSubstringFallbackCandidates {
					seenTerm[term] = struct{}{}
					uniqueTerms = append(uniqueTerms, term)
				}
			}
		}
		if len(termParts) > 0 {
			clauseSQL = append(clauseSQL, "("+strings.Join(termParts, " AND ")+")")
		}
	}
	if len(clauseSQL) == 0 {
		return existing, nil
	}

	sqlQ := `SELECT ` + observationSelectColumns + `
		FROM observations o
		WHERE ` + candidateFilter + `o.deleted_at IS NULL AND o.archived_at IS NULL AND (` + strings.Join(clauseSQL, " OR ") + `)`
	sqlQ, args = appendSearchProjectScopeFilter(sqlQ, args, "o.", opts.Project, opts.Scope)
	if opts.Type != "" {
		sqlQ += " AND o.type=?"
		args = append(args, opts.Type)
	}
	sqlQ += memoryClassProfileClause(opts.Profile, "o.memory_class")
	if opts.Since != "" {
		sqlQ += " AND o.created_at>=?"
		args = append(args, opts.Since)
	}
	if opts.Until != "" {
		sqlQ += " AND o.created_at<?"
		args = append(args, opts.Until)
	}
	if opts.RootPath != "" {
		sqlQ += " AND (o.memory_path=? OR o.memory_path LIKE ? ESCAPE '\\')"
		args = append(args, opts.RootPath, searchPathPattern(opts.RootPath))
	}
	if !opts.IncludeStale {
		sqlQ += " AND o.stale_at IS NULL AND o.summary_state != 'stale' AND " + validObservationSourcesSQL("o")
	}

	titleScoreParts := make([]string, 0, len(uniqueTerms))
	titleArgs := make([]any, 0, len(uniqueTerms)*2)
	for _, term := range uniqueTerms {
		titleScoreParts = append(titleScoreParts, `(CASE WHEN instr(lower(o.title), lower(?)) > 0 THEN 3 ELSE 0 END + CASE WHEN instr(lower(ifnull(o.topic_key, '')), lower(?)) > 0 THEN 2 ELSE 0 END)`)
		titleArgs = append(titleArgs, term, term)
	}
	titleScoreExpr := "0"
	if len(titleScoreParts) > 0 {
		titleScoreExpr = strings.Join(titleScoreParts, " + ")
	}

	scanLimit := remaining*5 + len(existing)
	maxScan := s.cfg.MaxSearchResults * 4
	if maxScan < 100 {
		maxScan = 100
	}
	if scanLimit > maxScan {
		scanLimit = maxScan
	}
	offset := 0
	if len(existing) == 0 {
		offset = maxSearchOffset(opts.Offset)
	}

	sqlQ += " ORDER BY (o.topic_key=?) DESC, (" + titleScoreExpr + ") DESC, o.pinned DESC, o.last_recall_at DESC, o.created_at DESC, o.id DESC LIMIT ? OFFSET ?"
	args = append(args, query)
	args = append(args, titleArgs...)
	args = append(args, scanLimit, offset)

	rows, err := s.queryItHook(tx, sqlQ, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	seen := make(map[int64]bool, len(existing))
	for _, r := range existing {
		seen[r.ID] = true
	}

	var fallback []SearchResult
	for rows.Next() {
		r, err := scanSearchObservation(rows)
		if err != nil {
			return nil, err
		}
		if seen[r.ID] {
			continue
		}
		titleLower := normalizeSearchText(r.Title)
		contentLower := normalizeSearchText(r.Content)
		topicLower := normalizeSearchText(derefString(r.TopicKey))
		fullText := normalizeSearchText(r.Title + "\n" + r.Content + "\n" + derefString(r.TopicKey))

		matchedClause := false
		for _, clause := range clauses {
			if matchesQueryGroups(fullText, clause, "all") {
				matchedClause = true
				break
			}
		}
		if !matchedClause {
			continue
		}
		if len(negClauses) > 0 && matchesAnyExcludedClause(r.Observation, negClauses) {
			continue
		}

		fieldScore := 0.0
		for _, term := range uniqueTerms {
			if containsSearchTerm(titleLower, term) {
				fieldScore += 3
			}
			if containsSearchTerm(topicLower, term) {
				fieldScore += 2
			}
			if containsSearchTerm(contentLower, term) {
				fieldScore++
			}
		}
		if fieldScore <= 0 {
			fieldScore = 1
		}
		r.ScoreSource = "substring_match"
		if r.TopicKey != nil && *r.TopicKey == query {
			r.Rank = -1000
		} else {
			r.Rank = -0.01 * fieldScore
		}
		seen[r.ID] = true
		fallback = append(fallback, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	orderSearchResultsByRecall(fallback)
	if len(fallback) > remaining {
		fallback = fallback[:remaining]
	}
	combined := append(existing, fallback...)
	orderSearchResultsByRecall(combined)
	return combined, nil
}

// quotedPhrases wraps each value in an FTS phrase, escaping embedded quotes.
func quotedPhrases(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, `"`+strings.ReplaceAll(value, `"`, `""`)+`"`)
	}
	return out
}
