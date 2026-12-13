package store

import (
	"errors"
	"strings"
	"testing"
)

func seedB203Observations(t *testing.T, s *Store) (int64, int64, int64) {
	t.Helper()
	if err := s.CreateSession("b203-ses", "bughunt2", "/tmp/bughunt2"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id1, err := s.AddObservation(AddObservationParams{
		SessionID:   "b203-ses",
		Project:     "bughunt2",
		Scope:       "project",
		Type:        "decision",
		MemoryClass: MemoryClassProject,
		Title:       "数据库连接池配置",
		Content:     "使用 PostgreSQL 的 pgxpool 驱动配置最大连接数，匹配 *.go 文件，备注 NEAR 驱动与 type:decision 片段，记录 title:数据库连接池配置 详情。",
	})
	if err != nil {
		t.Fatalf("AddObservation #1: %v", err)
	}
	id2, err := s.AddObservation(AddObservationParams{
		SessionID:   "b203-ses",
		Project:     "bughunt2",
		Scope:       "project",
		Type:        "architecture",
		MemoryClass: MemoryClassProject,
		Title:       "JWT 认证约定",
		Content:     "后端接口统一使用 RS256 签发短期令牌，要求版本 ^0.4.1，刷新令牌存 HttpOnly Cookie。",
	})
	if err != nil {
		t.Fatalf("AddObservation #2: %v", err)
	}
	id3, err := s.AddObservation(AddObservationParams{
		SessionID:   "b203-ses",
		Project:     "bughunt2",
		Scope:       "project",
		Type:        "decision",
		MemoryClass: MemoryClassProject,
		Title:       "连接池与令牌联动",
		Content:     "同时涉及 PostgreSQL 连接池 与 RS256 令牌 的综合集成记录。",
	})
	if err != nil {
		t.Fatalf("AddObservation #3: %v", err)
	}
	return id1, id2, id3
}

// B2-03: In default non-raw-fts search mode, FTS-shaped characters/tokens
// (*, ^, literal NEAR, field:val) must not cause hasFTSSyntax() to bypass
// searchCJKRanked / substring fallback and zero out continuous CJK matches or
// leave QueryTerms nil. Explicit uppercase NOT in default mode must exclude
// documents matching the negated clause instead of degrading into AND.
func TestB2_03_DefaultSearchHandlesFTSShapedQueriesAndExplicitNOT(t *testing.T) {
	s := newTestStore(t)
	id1, id2, id3 := seedB203Observations(t, s)

	cjkLiteralCases := []struct {
		name   string
		query  string
		wantID int64
	}{
		{name: "asterisk_with_cjk", query: "连接池 *", wantID: id1},
		{name: "caret_with_cjk", query: "令牌 ^0.4.1", wantID: id2},
		{name: "literal_NEAR_with_cjk", query: "NEAR 驱动", wantID: id1},
		{name: "literal_type_colon_with_cjk", query: "type:decision 连接池", wantID: id1},
		{name: "literal_title_colon_with_cjk", query: "title:连接池", wantID: id1},
	}

	for _, tc := range cjkLiteralCases {
		t.Run(tc.name, func(t *testing.T) {
			results, err := s.Search(tc.query, SearchOptions{Project: "bughunt2", Limit: 10})
			if err != nil {
				t.Fatalf("Search(%q): %v", tc.query, err)
			}
			if !resultHasID(results, tc.wantID) {
				t.Fatalf("Search(%q) returned %d results (want id=%d): %+v", tc.query, len(results), tc.wantID, results)
			}

			resp, err := s.SearchDetailed(tc.query, SearchOptions{Project: "bughunt2", Limit: 10})
			if err != nil {
				t.Fatalf("SearchDetailed(%q): %v", tc.query, err)
			}
			if !resultHasID(resp.Results, tc.wantID) {
				t.Fatalf("SearchDetailed(%q) returned %d results (want id=%d): %+v", tc.query, len(resp.Results), tc.wantID, resp.Results)
			}
			if len(resp.QueryTerms) == 0 {
				t.Fatalf("SearchDetailed(%q) returned empty/nil QueryTerms", tc.query)
			}
		})
	}

	notCases := []struct {
		name      string
		query     string
		wantID    int64
		excludeID []int64
	}{
		{
			name:      "english_NOT_exclusion",
			query:     "PostgreSQL NOT RS256",
			wantID:    id1,
			excludeID: []int64{id2, id3},
		},
		{
			name:      "cjk_NOT_exclusion",
			query:     "连接池 NOT 令牌",
			wantID:    id1,
			excludeID: []int64{id2, id3},
		},
	}

	for _, tc := range notCases {
		t.Run(tc.name, func(t *testing.T) {
			results, err := s.Search(tc.query, SearchOptions{Project: "bughunt2", Limit: 10})
			if err != nil {
				t.Fatalf("Search(%q): %v", tc.query, err)
			}
			if !resultHasID(results, tc.wantID) {
				t.Fatalf("Search(%q) returned %d results (want id=%d): %+v", tc.query, len(results), tc.wantID, results)
			}
			for _, ex := range tc.excludeID {
				if resultHasID(results, ex) {
					t.Fatalf("Search(%q) failed to exclude id=%d: %+v", tc.query, ex, results)
				}
			}

			resp, err := s.SearchDetailed(tc.query, SearchOptions{Project: "bughunt2", Limit: 10})
			if err != nil {
				t.Fatalf("SearchDetailed(%q): %v", tc.query, err)
			}
			if !resultHasID(resp.Results, tc.wantID) {
				t.Fatalf("SearchDetailed(%q) returned %d results (want id=%d): %+v", tc.query, len(resp.Results), tc.wantID, resp.Results)
			}
			for _, ex := range tc.excludeID {
				if resultHasID(resp.Results, ex) {
					t.Fatalf("SearchDetailed(%q) failed to exclude id=%d: %+v", tc.query, ex, resp.Results)
				}
			}
		})
	}
}

func TestB2_03_HierarchicalSearchHonorsExplicitNOTPerObservation(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("b203-hierarchy-not", "bughunt2", "/tmp/bughunt2"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cleanID, err := s.AddObservation(AddObservationParams{
		SessionID: "b203-hierarchy-not", Project: "bughunt2", Scope: "project",
		Type: "decision", MemoryClass: MemoryClassProject, MemoryPath: "project/cache/clean",
		Title: "Hierarchy cache marker", Content: "Hierarchycachemarker uses the stable cache path.",
	})
	if err != nil {
		t.Fatalf("AddObservation clean: %v", err)
	}
	negativeID, err := s.AddObservation(AddObservationParams{
		SessionID: "b203-hierarchy-not", Project: "bughunt2", Scope: "project",
		Type: "decision", MemoryClass: MemoryClassProject, MemoryPath: "project/cache/negative",
		Title:   "Hierarchy cache marker with poisonmarker",
		Content: "Hierarchycachemarker also mentions poisonmarker.",
	})
	if err != nil {
		t.Fatalf("AddObservation negative: %v", err)
	}
	nodes, err := s.ListMemoryNodes("bughunt2", "project")
	if err != nil {
		t.Fatalf("ListMemoryNodes: %v", err)
	}
	parentHasNegative := false
	for _, node := range nodes {
		if node.Path == "project/cache" && strings.Contains(strings.ToLower(node.Abstract+"\n"+node.Overview), "poisonmarker") {
			parentHasNegative = true
			break
		}
	}
	if !parentHasNegative {
		t.Fatal("test setup did not place poisonmarker in the parent node summary")
	}
	query := "Hierarchycachemarker NOT poisonmarker"
	flat, err := s.SearchDetailed(query, SearchOptions{Project: "bughunt2", Strategy: SearchStrategyFlat, Limit: 10})
	if err != nil {
		t.Fatalf("flat SearchDetailed: %v", err)
	}
	hierarchical, err := s.SearchDetailed(query, SearchOptions{Project: "bughunt2", Strategy: SearchStrategyHierarchical, Limit: 10})
	if err != nil {
		t.Fatalf("hierarchical SearchDetailed: %v", err)
	}
	if !resultHasID(flat.Results, cleanID) {
		t.Fatalf("flat results missed clean observation %d: %+v", cleanID, flat.Results)
	}
	if resultHasID(flat.Results, negativeID) || resultHasID(hierarchical.Results, negativeID) {
		t.Fatalf("explicit NOT retained negative observation %d: flat=%+v hierarchical=%+v", negativeID, flat.Results, hierarchical.Results)
	}
	if !resultHasID(hierarchical.Results, cleanID) {
		t.Fatalf("hierarchical results missed clean observation %d when parent summary contains excluded term: %+v", cleanID, hierarchical.Results)
	}
}

// B2-09 (store Timeline): Missing observation error must remain ErrNotFound
// without repeating "not found: observation not found".
func TestB2_09_TimelineMissingObservationDoesNotDuplicateNotFound(t *testing.T) {
	s := newTestStore(t)
	_, err := s.Timeline(99999, 5, 5)
	if err == nil {
		t.Fatal("expected error for missing observation, got nil")
	}
	if !errors.Is(err, ErrObservationNotFound) {
		t.Fatalf("expected ErrObservationNotFound, got %v", err)
	}
	if strings.Count(strings.ToLower(err.Error()), "not found") > 1 {
		t.Fatalf("Timeline error duplicates \"not found\": %q", err.Error())
	}
}

func seedB208Observations(t *testing.T, s *Store) (int64, int64) {
	t.Helper()
	if err := s.CreateSession("b208-ses", "b208proj", "/tmp/b208proj"); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id1, err := s.AddObservation(AddObservationParams{
		SessionID:   "b208-ses",
		Project:     "b208proj",
		Scope:       "project",
		Type:        "note",
		MemoryClass: MemoryClassProject,
		MemoryPath:  "project/i18n/cjk",
		Title:       "多语言检索样本",
		Content:     "日本語テスト ひらがな カタカナ 한국어 테스트 データベース pgxpoolテスト",
	})
	if err != nil {
		t.Fatalf("AddObservation #1: %v", err)
	}
	id2, err := s.AddObservation(AddObservationParams{
		SessionID:   "b208-ses",
		Project:     "otherproj",
		Scope:       "project",
		Type:        "note",
		MemoryClass: MemoryClassProject,
		MemoryPath:  "project/i18n/other",
		Title:       "其他项目样本",
		Content:     "ひらがな カタカナ 한국어 테스트 データベース",
	})
	if err != nil {
		t.Fatalf("AddObservation #2: %v", err)
	}
	return id1, id2
}

// B2-08: Japanese Hiragana/Katakana (including prolonged sound mark ー) and
// Korean Hangul contiguous substring queries (both 2+ char n-grams and single
// characters) must match via CJK indexing and single-character fallback while
// preserving project/scope filters and precision.
func TestB208_KanaAndHangulSubstringSearch(t *testing.T) {
	s := newTestStore(t)
	id1, id2 := seedB208Observations(t, s)

	hitQueries := []string{
		"日本",
		"ひら",
		"ひ",
		"カタ",
		"カ",
		"テス",
		"한국",
		"한",
		"테스",
		"테",
		"データ",
		"ベース",
		"デー",
		"デ",
		"日本語テスト",
		"ひら OR 한국",
		"ひ AND 한",
		"pgxpool テスト",
	}
	for _, q := range hitQueries {
		t.Run("search_"+q, func(t *testing.T) {
			results, err := s.Search(q, SearchOptions{Project: "b208proj", Scope: "project", Limit: 10})
			if err != nil {
				t.Fatalf("Search(%q): %v", q, err)
			}
			if !resultHasID(results, id1) {
				t.Fatalf("Search(%q) missed id=%d: %+v", q, id1, results)
			}
			if resultHasID(results, id2) {
				t.Fatalf("Search(%q) escaped project filter with id=%d: %+v", q, id2, results)
			}
		})
	}

	missQueries := []string{
		"さようなら",
		"コンピュータ",
		"안녕하세요",
		"ひら さようなら",
		"한국 안녕하세요",
	}
	for _, q := range missQueries {
		t.Run("miss_"+q, func(t *testing.T) {
			results, err := s.Search(q, SearchOptions{Project: "b208proj", Scope: "project", Limit: 10})
			if err != nil {
				t.Fatalf("Search(%q): %v", q, err)
			}
			if len(results) != 0 {
				t.Fatalf("Search(%q) returned unexpected results: %+v", q, results)
			}
		})
	}

	t.Run("readonly_preview_matches_kana_and_hangul", func(t *testing.T) {
		for _, q := range []string{"ひら", "ひ", "한국", "한", "データ"} {
			results, err := s.SearchPreview(q, SearchOptions{Project: "b208proj", Scope: "project", Limit: 10})
			if err != nil {
				t.Fatalf("SearchPreview(%q): %v", q, err)
			}
			if !resultHasID(results, id1) {
				t.Fatalf("SearchPreview(%q) missed id=%d: %+v", q, id1, results)
			}
		}
	})

	t.Run("hierarchical_matches_kana_and_hangul", func(t *testing.T) {
		for _, q := range []string{"ひら", "ひ", "한국", "한"} {
			resp, err := s.SearchDetailed(q, SearchOptions{
				Project:  "b208proj",
				Scope:    "project",
				Strategy: SearchStrategyHierarchical,
				Limit:    10,
			})
			if err != nil {
				t.Fatalf("SearchDetailed(%q, hierarchical): %v", q, err)
			}
			if !resultHasID(resp.Results, id1) {
				t.Fatalf("SearchDetailed(%q, hierarchical) missed id=%d: %+v", q, id1, resp.Results)
			}
		}
	})
}

// B2-08 (upgrade compatibility): An existing database that already built the v1
// CJK index (Han-only tokens, clean dirty queue) must automatically reindex so
// previously stored Kana and Hangul observations become searchable.
func TestB208_UpgradesExistingV1CJKIndexForKanaAndHangul(t *testing.T) {
	s := newTestStore(t)
	id1, _ := seedB208Observations(t, s)

	// Simulate a legacy v1 CJK index state where observations_cjk_fts was built
	// with Han-only splitting (so "ひらがな" and "한국어" were stored only as whole
	// tokens without 2-gram substrings) and observations_cjk_dirty is empty.
	if _, err := s.DB().Exec(`
		CREATE VIRTUAL TABLE IF NOT EXISTS observations_cjk_fts USING fts5(title, content, topic_key);
		CREATE TABLE IF NOT EXISTS observations_cjk_dirty (id INTEGER PRIMARY KEY);
		DELETE FROM observations_cjk_fts;
		DELETE FROM observations_cjk_dirty;
		DELETE FROM store_metadata WHERE key LIKE 'cjk_bm25_%';
		INSERT INTO store_metadata(key, value) VALUES ('cjk_bm25_v1', 'ready');
		INSERT INTO observations_cjk_fts(rowid, title, content, topic_key)
		VALUES (?, '多语 语言 检 检索 样本', '日本 本語 日本語 テスト ひらがな カタカナ 한국어 테스트 データベース', '');
	`, id1); err != nil {
		t.Fatalf("seed legacy v1 index: %v", err)
	}

	for _, q := range []string{"ひら", "カタ", "한국", "データ"} {
		results, err := s.Search(q, SearchOptions{Project: "b208proj", Scope: "project", Limit: 10})
		if err != nil {
			t.Fatalf("Search(%q) after v1 upgrade: %v", q, err)
		}
		if !resultHasID(results, id1) {
			t.Fatalf("Search(%q) after v1 upgrade missed id=%d: %+v", q, id1, results)
		}
	}
}
