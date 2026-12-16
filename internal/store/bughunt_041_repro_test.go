package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func seedBug01Observations(t *testing.T, s *Store) (int64, int64) {
	t.Helper()
	if err := s.CreateSession("bug01-ses", "bughunt", "/tmp/bughunt"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id1, err := s.AddObservation(AddObservationParams{
		SessionID:   "bug01-ses",
		Project:     "bughunt",
		Scope:       "project",
		Type:        "decision",
		MemoryClass: MemoryClassProject,
		Title:       "数据库连接池配置",
		Content:     "使用 PostgreSQL 的 pgxpool 驱动配置最大连接数与超时参数",
	})
	if err != nil {
		t.Fatalf("AddObservation #1: %v", err)
	}
	id2, err := s.AddObservation(AddObservationParams{
		SessionID:   "bug01-ses",
		Project:     "bughunt",
		Scope:       "project",
		Type:        "architecture",
		MemoryClass: MemoryClassProject,
		Title:       "JWT 认证约定",
		Content:     "后端接口统一使用 RS256 签发短期令牌，刷新令牌存 HttpOnly Cookie。",
	})
	if err != nil {
		t.Fatalf("AddObservation #2: %v", err)
	}
	return id1, id2
}

func resultHasID(results []SearchResult, id int64) bool {
	for _, r := range results {
		if r.ID == id {
			return true
		}
	}
	return false
}

// BUG-01: CJK mixed natural-language queries containing punctuation (parentheses,
// colon) or English conjunctions (and/or) must not be misclassified as raw FTS
// syntax and zero out searchCJKRanked / substring fallback.
func TestBug01_CJKMixedPunctuationAndBooleanQueries(t *testing.T) {
	s := newTestStore(t)
	id1, id2 := seedBug01Observations(t, s)

	singleHitQueries := []string{
		"连接池 (pgxpool)",
		"连接池: pgxpool",
		"连接池 and pgxpool",
		"连接池 AND 驱动",
	}
	for _, q := range singleHitQueries {
		t.Run("default_"+q, func(t *testing.T) {
			results, err := s.Search(q, SearchOptions{Project: "bughunt", Limit: 10})
			if err != nil {
				t.Fatalf("Search(%q): %v", q, err)
			}
			if !resultHasID(results, id1) {
				t.Fatalf("Search(%q) returned %d results (want id=%d): %+v", q, len(results), id1, results)
			}
		})
	}

	t.Run("match_mode_any_with_OR", func(t *testing.T) {
		results, err := s.Search("连接池 OR 令牌", SearchOptions{Project: "bughunt", MatchMode: "any", Limit: 10})
		if err != nil {
			t.Fatalf("Search(OR, any): %v", err)
		}
		if !resultHasID(results, id1) || !resultHasID(results, id2) {
			t.Fatalf("Search(\"连接池 OR 令牌\", match_mode=any) returned %d results, want both %d and %d: %+v", len(results), id1, id2, results)
		}
	})

	t.Run("default_mode_english_OR_disjunction", func(t *testing.T) {
		results, err := s.Search("PostgreSQL OR RS256", SearchOptions{Project: "bughunt", Limit: 10})
		if err != nil {
			t.Fatalf("Search(\"PostgreSQL OR RS256\"): %v", err)
		}
		if !resultHasID(results, id1) || !resultHasID(results, id2) {
			t.Fatalf("Search(\"PostgreSQL OR RS256\") returned %d results, want both %d and %d: %+v", len(results), id1, id2, results)
		}
	})

	t.Run("default_mode_cjk_and_mixed_OR_disjunction", func(t *testing.T) {
		for _, q := range []string{"连接池 OR 令牌", "连接池 OR RS256"} {
			results, err := s.Search(q, SearchOptions{Project: "bughunt", Limit: 10})
			if err != nil {
				t.Fatalf("Search(%q): %v", q, err)
			}
			if !resultHasID(results, id1) || !resultHasID(results, id2) {
				t.Fatalf("Search(%q) returned %d results, want both %d and %d: %+v", q, len(results), id1, id2, results)
			}
		}
	})

	t.Run("default_mode_multi_term_clauses_OR", func(t *testing.T) {
		results, err := s.Search("PostgreSQL pgxpool OR RS256 Cookie", SearchOptions{Project: "bughunt", Limit: 10})
		if err != nil {
			t.Fatalf("Search multi-term OR: %v", err)
		}
		if !resultHasID(results, id1) || !resultHasID(results, id2) {
			t.Fatalf("Search multi-term OR returned %d results, want both %d and %d: %+v", len(results), id1, id2, results)
		}
		// Ensure AND is still enforced within each OR clause: "PostgreSQL missingterm" does not match #1.
		narrowed, err := s.Search("PostgreSQL missingterm OR RS256 Cookie", SearchOptions{Project: "bughunt", Limit: 10})
		if err != nil {
			t.Fatalf("Search narrowed multi-term OR: %v", err)
		}
		if resultHasID(narrowed, id1) || !resultHasID(narrowed, id2) {
			t.Fatalf("Search narrowed multi-term OR returned %+v, want only id=%d", narrowed, id2)
		}
	})

	t.Run("default_mode_dangling_OR_safe", func(t *testing.T) {
		for _, q := range []string{"PostgreSQL OR", "OR RS256", "OR"} {
			if _, err := s.Search(q, SearchOptions{Project: "bughunt", Limit: 10}); err != nil {
				t.Fatalf("Search(%q) errored: %v", q, err)
			}
		}
	})

	t.Run("detailed_populates_query_terms_for_cjk_punctuation", func(t *testing.T) {
		resp, err := s.SearchDetailed("连接池 (pgxpool)", SearchOptions{Project: "bughunt", Limit: 10})
		if err != nil {
			t.Fatalf("SearchDetailed: %v", err)
		}
		if !resultHasID(resp.Results, id1) {
			t.Fatalf("SearchDetailed(\"连接池 (pgxpool)\") missed id=%d: %+v", id1, resp.Results)
		}
		if len(resp.QueryTerms) == 0 {
			t.Fatalf("SearchDetailed(\"连接池 (pgxpool)\") returned empty QueryTerms")
		}
	})
}

// BUG-01 (hierarchical OR): Hierarchical strategy must select branch nodes
// matching any explicit uppercase OR clause and filter sibling observations via
// filterAnyClauseTerms (preserving full-clause matches and dropping unrelated
// or partial-clause siblings).
func TestBug01_HierarchicalStrategyWithExplicitOR(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("bug01-hier", "bughunt", "/tmp/bughunt"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	idDB, err := s.AddObservation(AddObservationParams{
		SessionID:   "bug01-hier",
		Project:     "bughunt",
		Scope:       "project",
		Type:        "decision",
		MemoryClass: MemoryClassProject,
		MemoryPath:  "project/database/postgresql",
		Title:       "数据库连接池配置",
		Content:     "使用 PostgreSQL 的 pgxpool 驱动配置最大连接数与超时参数",
	})
	if err != nil {
		t.Fatalf("AddObservation db: %v", err)
	}
	idSiblingNoise, err := s.AddObservation(AddObservationParams{
		SessionID:   "bug01-hier",
		Project:     "bughunt",
		Scope:       "project",
		Type:        "decision",
		MemoryClass: MemoryClassProject,
		MemoryPath:  "project/database/postgresql",
		Title:       "磁盘清理计划",
		Content:     "每周日凌晨归档旧日志文件",
	})
	if err != nil {
		t.Fatalf("AddObservation sibling noise: %v", err)
	}
	idAuth, err := s.AddObservation(AddObservationParams{
		SessionID:   "bug01-hier",
		Project:     "bughunt",
		Scope:       "project",
		Type:        "architecture",
		MemoryClass: MemoryClassProject,
		MemoryPath:  "project/auth/rs256",
		Title:       "JWT 认证约定",
		Content:     "后端接口统一使用 RS256 签发短期令牌，刷新令牌存 HttpOnly Cookie。",
	})
	if err != nil {
		t.Fatalf("AddObservation auth: %v", err)
	}

	resp, err := s.SearchDetailed("PostgreSQL OR RS256", SearchOptions{
		Project:  "bughunt",
		Strategy: SearchStrategyHierarchical,
		Trace:    true,
		Limit:    10,
	})
	if err != nil {
		t.Fatalf("SearchDetailed hierarchical OR: %v", err)
	}
	if resp.StrategyUsed != SearchStrategyHierarchical {
		t.Fatalf("StrategyUsed = %q, want %q", resp.StrategyUsed, SearchStrategyHierarchical)
	}
	if !resultHasID(resp.Results, idDB) || !resultHasID(resp.Results, idAuth) {
		t.Fatalf("hierarchical OR results missing expected ids (%d, %d): %+v", idDB, idAuth, resp.Results)
	}
	if resultHasID(resp.Results, idSiblingNoise) {
		t.Fatalf("hierarchical OR failed to filter unrelated sibling observation id=%d: %+v", idSiblingNoise, resp.Results)
	}

	matchedNodes := map[string]bool{}
	for _, entry := range resp.Trace {
		if entry.Stage == "hierarchy_nodes" && entry.Reason == "node_match" {
			matchedNodes[entry.Path] = true
		}
	}
	if !matchedNodes["project/database/postgresql"] || !matchedNodes["project/auth/rs256"] {
		t.Fatalf("hierarchical OR did not match both branch nodes in trace (got %v): %+v", matchedNodes, resp.Trace)
	}

	// Direct check of filterAnyClauseTerms: multi-term clauses still enforce AND
	// inside each clause and OR across clauses.
	candidates := []SearchResult{
		{Observation: Observation{ID: 1, Title: "Full clause 1", Content: "PostgreSQL pgxpool"}},
		{Observation: Observation{ID: 2, Title: "Partial clause 1", Content: "PostgreSQL only"}},
		{Observation: Observation{ID: 3, Title: "Full clause 2", Content: "RS256 Cookie"}},
		{Observation: Observation{ID: 4, Title: "Unrelated", Content: "磁盘清理计划"}},
	}
	filtered := filterAnyClauseTerms(candidates, []string{"PostgreSQL pgxpool", "RS256 Cookie"})
	if !resultHasID(filtered, 1) || !resultHasID(filtered, 3) {
		t.Fatalf("filterAnyClauseTerms dropped valid clause matches: %+v", filtered)
	}
	if resultHasID(filtered, 2) || resultHasID(filtered, 4) {
		t.Fatalf("filterAnyClauseTerms kept partial or unrelated candidate: %+v", filtered)
	}
}

// BUG-03: Write commands (save/import/projects create/store init) open the store
// with RequireExisting=false. That branch must also use _txlock=immediate so
// transactions acquire the write lock at BEGIN and honor busy_timeout instead of
// failing with immediate SQLITE_BUSY on read->write upgrade.
func TestBug03_StoreCreateOrOpenUsesImmediateTransactions(t *testing.T) {
	dir := t.TempDir()
	cfg := mustDefaultConfig(t)
	cfg.DataDir = dir
	cfg.RequireExisting = false
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New(RequireExisting=false): %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if err := s.CreateSession("ses-bug03", "proj", dir); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	tx, err := s.db.Begin()
	if err != nil {
		t.Fatalf("begin store tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM observations`).Scan(&n); err != nil {
		t.Fatalf("read inside store tx: %v", err)
	}

	dbPath := filepath.Join(dir, "recalldock.db")
	other, err := sql.Open("sqlite", sqliteFileURI(dbPath, "mode=rw&_txlock=immediate&_pragma=busy_timeout(0)"))
	if err != nil {
		t.Fatalf("open independent sqlite conn: %v", err)
	}
	defer other.Close()
	other.SetMaxOpenConns(1)

	otx, beginErr := other.Begin()
	if beginErr == nil {
		_ = otx.Rollback()
		t.Fatal("RequireExisting=false store transaction did not hold immediate write lock at BEGIN (missing _txlock=immediate)")
	}
	if !isRetryableSQLiteLockError(beginErr) {
		t.Fatalf("independent BEGIN error = %v, want SQLite busy/locked error", beginErr)
	}
}

// BUG-12 (item 5): AddObservationNew length limit error should tell the caller
// what the actual maximum length limit is.
func TestBug12_AddObservationNewLengthLimitErrorReportsLimit(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("ses-len", "bughunt", "/tmp/bughunt"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	oversized := strings.Repeat("a", s.cfg.MaxObservationLength+10)
	_, err := s.AddObservationNew(AddObservationParams{
		SessionID: "ses-len",
		Project:   "bughunt",
		Type:      "decision",
		Title:     "Oversized observation",
		Content:   oversized,
	})
	if err == nil {
		t.Fatal("expected length limit error, got nil")
	}
	wantLimit := strconv.Itoa(s.cfg.MaxObservationLength)
	if !strings.Contains(err.Error(), wantLimit) {
		t.Fatalf("length limit error %q does not include limit %s", err.Error(), wantLimit)
	}
}

// BUG-02: Single-character CJK queries (e.g. "池") must not silently return 0
// results when stored memories contain that character inside a multi-character
// Han run. Bounded substring fallback must also preserve filters, ranking
// (title over content and unified Rank ordering when combined with FTS hits),
// read-only SearchPreview, match_mode, explicit OR, and stopword rejection.
func TestBug02_SingleCharCJKSearch(t *testing.T) {
	s := newTestStore(t)
	id1, id2 := seedBug01Observations(t, s)

	// Add a second memory in the same project where "池" only appears in content,
	// plus out-of-project and out-of-scope decoys that also contain "池".
	idContentOnly, err := s.AddObservation(AddObservationParams{
		SessionID:   "bug01-ses",
		Project:     "bughunt",
		Scope:       "project",
		Type:        "decision",
		MemoryClass: MemoryClassProject,
		Title:       "缓存策略",
		Content:     "连接池参数在高压场景下按需扩容。",
	})
	if err != nil {
		t.Fatalf("AddObservation content-only: %v", err)
	}
	if err := s.CreateSession("bug02-other", "otherproj", "/tmp/otherproj"); err != nil {
		t.Fatalf("CreateSession other: %v", err)
	}
	idWrongProj, err := s.AddObservation(AddObservationParams{
		SessionID:   "bug02-other",
		Project:     "otherproj",
		Scope:       "project",
		Type:        "decision",
		MemoryClass: MemoryClassProject,
		Title:       "线程池",
		Content:     "其他项目的线程池配置。",
	})
	if err != nil {
		t.Fatalf("AddObservation wrong project: %v", err)
	}
	idPersonal, err := s.AddObservation(AddObservationParams{
		SessionID:   "bug01-ses",
		Project:     "bughunt",
		Scope:       "personal",
		Type:        "decision",
		MemoryClass: MemoryClassProject,
		Title:       "个人连接池笔记",
		Content:     "个人范围连接池记录。",
	})
	if err != nil {
		t.Fatalf("AddObservation personal: %v", err)
	}

	t.Run("single_han_search_hits_and_ranks_title_above_content", func(t *testing.T) {
		results, err := s.Search("池", SearchOptions{Project: "bughunt", Scope: "project", Limit: 10})
		if err != nil {
			t.Fatalf("Search(\"池\"): %v", err)
		}
		if !resultHasID(results, id1) || !resultHasID(results, idContentOnly) {
			t.Fatalf("Search(\"池\") missed expected results (want %d and %d): %+v", id1, idContentOnly, results)
		}
		if resultHasID(results, idWrongProj) || resultHasID(results, idPersonal) || resultHasID(results, id2) {
			t.Fatalf("Search(\"池\") escaped project/scope filter or returned unrelated row: %+v", results)
		}
		if results[0].ID != id1 {
			t.Fatalf("expected title hit id=%d to rank above content-only hit id=%d, got order: %+v", id1, idContentOnly, results)
		}
	})

	t.Run("single_han_detailed_explain_empty_and_preview", func(t *testing.T) {
		resp, err := s.SearchDetailed("池", SearchOptions{
			Project:      "bughunt",
			Scope:        "project",
			ExplainEmpty: true,
			Trace:        true,
			Limit:        10,
		})
		if err != nil {
			t.Fatalf("SearchDetailed(\"池\"): %v", err)
		}
		if len(resp.Results) != 2 || resp.Results[0].ID != id1 {
			t.Fatalf("SearchDetailed(\"池\") got %+v, want 2 results with title hit id=%d first", resp.Results, id1)
		}
		if resp.EmptyReason != "" {
			t.Fatalf("expected empty EmptyReason on match, got %q", resp.EmptyReason)
		}

		// Read-only preview must also find single-Han matches without mutating DB.
		preview, err := s.SearchPreview("池", SearchOptions{Project: "bughunt", Scope: "project", Limit: 10})
		if err != nil {
			t.Fatalf("SearchPreview(\"池\"): %v", err)
		}
		if !resultHasID(preview, id1) || !resultHasID(preview, idContentOnly) {
			t.Fatalf("SearchPreview(\"池\") missed expected results: %+v", preview)
		}
	})

	t.Run("single_han_mixed_with_ascii_and_explicit_OR", func(t *testing.T) {
		// AND with ASCII token respects word boundaries ("pgxpool" matches, "pgx" does not).
		hit, err := s.Search("池 pgxpool", SearchOptions{Project: "bughunt", Scope: "project", Limit: 10})
		if err != nil {
			t.Fatalf("Search(\"池 pgxpool\"): %v", err)
		}
		if len(hit) != 1 || hit[0].ID != id1 {
			t.Fatalf("Search(\"池 pgxpool\") got %+v, want only id=%d", hit, id1)
		}
		miss, err := s.Search("池 pgx", SearchOptions{Project: "bughunt", Scope: "project", Limit: 10})
		if err != nil {
			t.Fatalf("Search(\"池 pgx\"): %v", err)
		}
		if len(miss) != 0 {
			t.Fatalf("Search(\"池 pgx\") should respect ASCII word boundary, got %+v", miss)
		}

		// Explicit OR with single Han combines FTS and single-Han fallback matches
		// in unified Rank order.
		orResults, err := s.Search("池 OR RS256", SearchOptions{Project: "bughunt", Scope: "project", Limit: 10})
		if err != nil {
			t.Fatalf("Search(\"池 OR RS256\"): %v", err)
		}
		if !resultHasID(orResults, id1) || !resultHasID(orResults, id2) {
			t.Fatalf("Search(\"池 OR RS256\") must return both id=%d and id=%d: %+v", id1, id2, orResults)
		}
		for i := 1; i < len(orResults); i++ {
			if orResults[i-1].Rank > orResults[i].Rank {
				t.Fatalf("merged FTS + fallback results not ordered by Rank: %+v", orResults)
			}
		}

		// Exact topic_key hit recovered by single-Han fallback must rank ahead of
		// non-exact FTS hits after unified ordering (use an isolated store so it
		// does not perturb subsequent subtests).
		t.Run("exact_topic_key_fallback_ranks_ahead_of_fts", func(t *testing.T) {
			isolated := newTestStore(t)
			_, _ = seedBug01Observations(t, isolated)
			exactTopic := "池 OR RS256"
			idExactTopic, err := isolated.AddObservation(AddObservationParams{
				SessionID:   "bug01-ses",
				Project:     "bughunt",
				Scope:       "project",
				Type:        "decision",
				MemoryClass: MemoryClassProject,
				TopicKey:    exactTopic,
				Title:       "数据库连接池说明",
				Content:     "仅包含单字池的精确主题记录。",
			})
			if err != nil {
				t.Fatalf("AddObservation exact topic: %v", err)
			}
			exactResults, err := isolated.Search(exactTopic, SearchOptions{Project: "bughunt", Scope: "project", Limit: 10})
			if err != nil {
				t.Fatalf("Search(%q) with exact topic: %v", exactTopic, err)
			}
			if len(exactResults) == 0 || exactResults[0].ID != idExactTopic {
				t.Fatalf("expected exact topic_key fallback hit id=%d to rank first ahead of FTS hits, got %+v", idExactTopic, exactResults)
			}
		})

		// match_mode=any with single Han + another CJK term.
		anyResults, err := s.Search("池 令牌", SearchOptions{Project: "bughunt", Scope: "project", MatchMode: "any", Limit: 10})
		if err != nil {
			t.Fatalf("Search(\"池 令牌\", any): %v", err)
		}
		if !resultHasID(anyResults, id1) || !resultHasID(anyResults, id2) {
			t.Fatalf("Search(\"池 令牌\", any) must return both id=%d and id=%d: %+v", id1, id2, anyResults)
		}
	})

	t.Run("single_han_respects_limit_and_stopword_guard", func(t *testing.T) {
		limited, err := s.Search("池", SearchOptions{Project: "bughunt", Scope: "project", Limit: 1})
		if err != nil {
			t.Fatalf("Search(\"池\", limit=1): %v", err)
		}
		if len(limited) != 1 || limited[0].ID != id1 {
			t.Fatalf("Search(\"池\", limit=1) got %+v, want single top hit id=%d", limited, id1)
		}

		// Standalone ignored CJK stopword still returns ErrQueryHasNoTerms.
		if _, err := s.Search("的", SearchOptions{Project: "bughunt", Limit: 10}); !errors.Is(err, ErrQueryHasNoTerms) {
			t.Fatalf("Search(\"的\") err = %v, want ErrQueryHasNoTerms", err)
		}

		// Non-existent single Han still reports no_match cleanly.
		none, err := s.SearchDetailed("龙", SearchOptions{Project: "bughunt", ExplainEmpty: true, Limit: 10})
		if err != nil {
			t.Fatalf("SearchDetailed(\"龙\"): %v", err)
		}
		if len(none.Results) != 0 || none.EmptyReason != "no_match" {
			t.Fatalf("SearchDetailed(\"龙\") got results=%d reason=%q, want 0 / no_match", len(none.Results), none.EmptyReason)
		}
	})
}
