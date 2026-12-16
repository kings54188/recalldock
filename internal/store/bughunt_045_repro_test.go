package store

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestB401_HierarchicalNFKCNodeMatchFilterAndCoverage(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("b401", "bughunt4", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	add := func(path, title, content, abstract, overview string) int64 {
		t.Helper()
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "b401", Project: "bughunt4", Scope: "project", Type: "decision",
			MemoryClass: MemoryClassProject, MemoryPath: path,
			Title: title, Content: content, Abstract: abstract, Overview: overview,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	hwNode := add("project/hw/node1", "Hier Halfwidth Node", "unrelated body text", "ﾊﾞｯｸｱｯﾌﾟ ガイドライン", "")
	fwNode := add("project/fw/node1", "Hier Fullwidth Node", "unrelated body text", "バックアップ ガイドライン", "")
	sharedHWK := add("project/shared/hwk", "SharedNode HWK", "ｻｰﾊﾞｰ details", "sharedmarker ｻｰﾊﾞｰ", "")
	hierNFKCOnly := add("project/i18n/hieronly", "Hier NFKC Only", "Plain English title body", "ﾊﾞｯｸｱｯﾌﾟ か\u3099きく ㄱㄴㅁ", "ﾃｽﾄ overview")

	t.Run("halfwidth katakana hits both halfwidth and fullwidth hierarchy nodes", func(t *testing.T) {
		resp, err := s.SearchDetailed("ﾊﾞｯｸｱｯﾌﾟ", SearchOptions{
			Project: "bughunt4", Strategy: SearchStrategyHierarchical, Limit: 20, Trace: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if resp.StrategyUsed != SearchStrategyHierarchical {
			t.Fatalf("strategy=%q, want hierarchical", resp.StrategyUsed)
		}
		for _, want := range []int64{hwNode, fwNode, hierNFKCOnly} {
			if !resultHasID(resp.Results, want) {
				t.Fatalf("query ﾊﾞｯｸｱｯﾌﾟ missed hierarchy id %d; got %+v", want, resp.Results)
			}
		}
		if resp.RecallSummary.HierarchyAdded < 3 {
			t.Fatalf("hierarchy_added=%d, want >= 3", resp.RecallSummary.HierarchyAdded)
		}
		for _, r := range resp.Results {
			if r.ID == hwNode && r.ScoreSource != "hierarchy_keyword_coverage" {
				t.Fatalf("hwNode score_source=%q, want hierarchy_keyword_coverage", r.ScoreSource)
			}
		}
	})

	for _, tc := range []struct {
		name   string
		query  string
		wantID int64
	}{
		{"mixed ascii and halfwidth katakana", "sharedmarker ｻｰﾊﾞｰ", sharedHWK},
		{"nfd dakuten kana", "か\u3099きく", hierNFKCOnly},
		{"nfc dakuten kana matches nfd abstract", "がきく", hierNFKCOnly},
		{"hangul compatibility jamo", "ㄱㄴㅁ", hierNFKCOnly},
		{"overview halfwidth katakana", "ﾃｽﾄ", hierNFKCOnly},
		{"explicit OR with NFKC hierarchy", "sharedmarker ｻｰﾊﾞｰ OR がきく", sharedHWK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := s.SearchDetailed(tc.query, SearchOptions{
				Project: "bughunt4", Strategy: SearchStrategyHierarchical, Limit: 20,
			})
			if err != nil {
				t.Fatal(err)
			}
			if resp.StrategyUsed != SearchStrategyHierarchical {
				t.Fatalf("strategy=%q, want hierarchical", resp.StrategyUsed)
			}
			if !resultHasID(resp.Results, tc.wantID) {
				t.Fatalf("query %q missed expected id %d; got %+v", tc.query, tc.wantID, resp.Results)
			}
		})
	}
}

func TestB402_FullwidthASCIIAndCompatNFKCSearch(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("b402", "bughunt4", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	fwMixed, err := s.AddObservation(AddObservationParams{
		SessionID: "b402", Project: "bughunt4", Scope: "project", Type: "note",
		Title: "FW Mixed", Content: "ＡＰＩ配置 ＶＰＮ连接 ２０２６年 ㎡面积 ①步骤",
	})
	if err != nil {
		t.Fatal(err)
	}
	fwPure, err := s.AddObservation(AddObservationParams{
		SessionID: "b402", Project: "bughunt4", Scope: "project", Type: "note",
		Title: "FW Pure", Content: "ＡＰＩ ＶＰＮ ２０２６ ㎡ ①",
	})
	if err != nil {
		t.Fatal(err)
	}
	asciiDoc, err := s.AddObservation(AddObservationParams{
		SessionID: "b402", Project: "bughunt4", Scope: "project", Type: "note",
		Title: "ASCII Only", Content: "API gateway standard 2026",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Read-only SearchPreview must find fullwidth/compat rows without creating observations_cjk_fts.
	for _, q := range []string{"ＡＰＩ", "API", "ＶＰＮ", "２０２６", "㎡", "①"} {
		t.Run("preview/"+q, func(t *testing.T) {
			res, err := s.SearchPreview(q, SearchOptions{Project: "bughunt4", Limit: 20})
			if err != nil {
				t.Fatalf("SearchPreview(%q): %v", q, err)
			}
			if !resultHasID(res, fwMixed) || !resultHasID(res, fwPure) {
				t.Fatalf("SearchPreview(%q) missed fw rows (mixed=%d pure=%d): %+v", q, fwMixed, fwPure, res)
			}
		})
	}
	var cjkTableCount int
	if err := s.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='observations_cjk_fts'").Scan(&cjkTableCount); err != nil {
		t.Fatal(err)
	}
	if cjkTableCount != 0 {
		t.Fatalf("SearchPreview mutated schema by creating observations_cjk_fts (count=%d)", cjkTableCount)
	}

	// Writable search must hit both fullwidth rows (and ASCII row where applicable).
	for _, tc := range []struct {
		query   string
		wantIDs []int64
	}{
		{"ＡＰＩ", []int64{fwMixed, fwPure, asciiDoc}},
		{"API", []int64{fwMixed, fwPure, asciiDoc}},
		{"ＶＰＮ", []int64{fwMixed, fwPure}},
		{"VPN", []int64{fwMixed, fwPure}},
		{"２０２６", []int64{fwMixed, fwPure, asciiDoc}},
		{"2026", []int64{fwMixed, fwPure, asciiDoc}},
		{"㎡", []int64{fwMixed, fwPure}},
		{"m2", []int64{fwMixed, fwPure}},
		{"①", []int64{fwMixed, fwPure}},
		{"1", []int64{fwMixed, fwPure}},
	} {
		t.Run("search/"+tc.query, func(t *testing.T) {
			resp, err := s.SearchDetailed(tc.query, SearchOptions{Project: "bughunt4", Strategy: SearchStrategyFlat, Limit: 20})
			if err != nil {
				t.Fatalf("SearchDetailed(%q): %v", tc.query, err)
			}
			for _, id := range tc.wantIDs {
				if !resultHasID(resp.Results, id) {
					t.Fatalf("query %q missed id %d; got %+v", tc.query, id, resp.Results)
				}
			}
		})
	}

	// Cross-form NOT must exclude fullwidth VPN rows even when queried in ASCII or fullwidth.
	for _, q := range []string{"ＡＰＩ NOT ＶＰＮ", "API NOT ＶＰＮ", "API NOT VPN"} {
		t.Run("not/"+q, func(t *testing.T) {
			resp, err := s.SearchDetailed(q, SearchOptions{Project: "bughunt4", Strategy: SearchStrategyFlat, Limit: 20})
			if err != nil {
				t.Fatalf("SearchDetailed(%q): %v", q, err)
			}
			if !resultHasID(resp.Results, asciiDoc) || resultHasID(resp.Results, fwMixed) || resultHasID(resp.Results, fwPure) {
				t.Fatalf("query %q NOT mismatch: ascii=%d mixed=%d pure=%d results=%+v", q, asciiDoc, fwMixed, fwPure, resp.Results)
			}
		})
	}
}

func TestB402_LegacyV2IndexRebuildsOnFullwidthASCIISearch(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("b402-v2", "bughunt4", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddObservation(AddObservationParams{
		SessionID: "b402-v2", Project: "bughunt4", Scope: "project", Type: "note",
		Title: "Legacy FW", Content: "ＡＰＩ ２０２６ ㎡ ①",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate 0.4.2 cjk_bm25_v2 index built before NFKC normalization.
	if _, err := s.db.Exec(`
		CREATE VIRTUAL TABLE IF NOT EXISTS observations_cjk_fts USING fts5(title, content, topic_key);
		CREATE TABLE IF NOT EXISTS observations_cjk_dirty (id INTEGER PRIMARY KEY);
		DELETE FROM observations_cjk_fts;
		DELETE FROM observations_cjk_dirty;
		DELETE FROM store_metadata WHERE key LIKE 'cjk_bm25_%';
		INSERT INTO store_metadata(key, value) VALUES ('cjk_bm25_v2', 'ready');
		INSERT INTO observations_cjk_fts(rowid, title, content, topic_key) VALUES (?, 'legacy fw', 'ａｐｉ ２０２６ ㎡ ①', '');
	`, id); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"ＡＰＩ", "API", "㎡", "①"} {
		resp, err := s.SearchDetailed(q, SearchOptions{Project: "bughunt4", Strategy: SearchStrategyFlat, Limit: 10})
		if err != nil {
			t.Fatalf("SearchDetailed(%q): %v", q, err)
		}
		if !resultHasID(resp.Results, id) {
			t.Fatalf("legacy v2 upgrade query %q missed id %d: %+v", q, id, resp.Results)
		}
	}
	var marker string
	if err := s.db.QueryRow("SELECT key FROM store_metadata WHERE key=?", cjkIndexMetadataKey).Scan(&marker); err != nil {
		t.Fatalf("active cjk metadata marker %q missing: %v", cjkIndexMetadataKey, err)
	}
}

func TestB403_HierarchicalNOTExcludesAbstractAndOverview(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("b403", "bughunt4", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	add := func(path, title, content, abstract, overview string) int64 {
		t.Helper()
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "b403", Project: "bughunt4", Scope: "project", Type: "decision",
			MemoryClass: MemoryClassProject, MemoryPath: path,
			Title: title, Content: content, Abstract: abstract, Overview: overview,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	absNeg := add("project/absneg/item", "Abstract Only Neg", "Clean title and body", "Hierarchyabsmarker secretpoison", "")
	ovNeg := add("project/ovneg/item", "Overview Only Neg", "Clean title and body", "Hierarchyabsmarker summary", "Contains overviewpoison detail")
	nfkcAbsNeg := add("project/nfkcneg/item", "NFKC Abs Neg", "Clean title and body", "Hierarchyabsmarker ｻｰﾊﾞｰpoison", "")
	clean := add("project/absneg/clean", "Clean Item", "Clean title and body", "Hierarchyabsmarker safe summary", "Clean overview")

	for _, tc := range []struct {
		query      string
		excludedID int64
	}{
		{"Hierarchyabsmarker NOT secretpoison", absNeg},
		{"Hierarchyabsmarker NOT overviewpoison", ovNeg},
		{"Hierarchyabsmarker NOT サーバーpoison", nfkcAbsNeg},
	} {
		t.Run(tc.query, func(t *testing.T) {
			resp, err := s.SearchDetailed(tc.query, SearchOptions{
				Project: "bughunt4", Strategy: SearchStrategyHierarchical, Limit: 20,
			})
			if err != nil {
				t.Fatal(err)
			}
			if resp.StrategyUsed != SearchStrategyHierarchical {
				t.Fatalf("strategy=%q, want hierarchical", resp.StrategyUsed)
			}
			if resultHasID(resp.Results, tc.excludedID) {
				t.Fatalf("query %q failed to exclude id %d (results=%+v)", tc.query, tc.excludedID, resp.Results)
			}
			if !resultHasID(resp.Results, clean) {
				t.Fatalf("query %q unexpectedly dropped clean id %d (results=%+v)", tc.query, clean, resp.Results)
			}
		})
	}
}

func TestB404_StoreReadOnlyRefusesUnsafePermissionsWithoutChmod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	dir := t.TempDir()
	cfg := FallbackConfig(dir)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(dir, "recalldock.db")
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0644); err != nil {
		t.Fatal(err)
	}

	roCfg := FallbackConfig(dir)
	roCfg.RequireExisting = true
	roCfg.ReadOnly = true
	ro, err := New(roCfg)
	if ro != nil {
		_ = ro.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "unsafe permissions") {
		t.Fatalf("ReadOnly New on 0755/0644: err=%v, want unsafe permissions error", err)
	}

	// Disk permissions must remain untouched (no silent chmod).
	if info, err := os.Lstat(dir); err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("data dir mode changed on read-only open: info=%v err=%v", info, err)
	}
	if info, err := os.Lstat(dbPath); err != nil || info.Mode().Perm() != 0644 {
		t.Fatalf("recalldock.db mode changed on read-only open: info=%v err=%v", info, err)
	}

	// Tightening dir only still refuses 0644 recalldock.db without chmod.
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ro, err = New(roCfg)
	if ro != nil {
		_ = ro.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "unsafe permissions 0644") {
		t.Fatalf("ReadOnly New on 0644 db: err=%v, want unsafe permissions 0644", err)
	}
	if info, err := os.Lstat(dbPath); err != nil || info.Mode().Perm() != 0644 {
		t.Fatalf("recalldock.db mode changed on read-only open: info=%v err=%v", info, err)
	}

	// Tightening both allows read-only open without mutating permissions.
	if err := os.Chmod(dbPath, 0600); err != nil {
		t.Fatal(err)
	}
	ro, err = New(roCfg)
	if err != nil {
		t.Fatalf("ReadOnly New on 0700/0600 failed: %v", err)
	}
	defer ro.Close()
	if _, err := ro.Stats(); err != nil {
		t.Fatalf("Stats on ReadOnly store failed: %v", err)
	}
}

func TestB402_FullwidthHighRelevanceNotTruncatedByASCIICandidates(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("b402-trunc", "revproj", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 25; i++ {
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "b402-trunc", Project: "revproj", Scope: "project", Type: "note",
			Title:   fmt.Sprintf("General note %d", i),
			Content: fmt.Sprintf("Body %d mentions api casually in passing among other words", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	fwExactTopicID, err := s.AddObservation(AddObservationParams{
		SessionID: "b402-trunc", Project: "revproj", Scope: "project", Type: "note",
		Title:    "ＡＰＩ",
		TopicKey: "ＡＰＩ",
		Content:  "ＡＰＩ ＶＰＮ ２０２６ ㎡ ①",
	})
	if err != nil {
		t.Fatal(err)
	}
	fwTitleOnlyID, err := s.AddObservation(AddObservationParams{
		SessionID: "b402-trunc", Project: "revproj", Scope: "project", Type: "note",
		Title:   "ＡＰＩ",
		Content: "ＡＰＩ gateway reference without topic key",
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		query string
		limit int
	}{
		{"ＡＰＩ", 5},
		{"ＡＰＩ", 20},
		{"API", 5},
		{"API", 20},
	} {
		t.Run(fmt.Sprintf("%s/limit-%d", tc.query, tc.limit), func(t *testing.T) {
			resp, err := s.SearchDetailed(tc.query, SearchOptions{
				Project: "revproj", Strategy: SearchStrategyFlat, Limit: tc.limit,
			})
			if err != nil {
				t.Fatalf("SearchDetailed(%q): %v", tc.query, err)
			}
			if len(resp.Results) == 0 {
				t.Fatalf("SearchDetailed(%q) returned 0 results", tc.query)
			}
			if resp.Results[0].ID != fwExactTopicID {
				t.Fatalf("SearchDetailed(%q) top result id=%d, want exact fullwidth topic id=%d (results=%+v)", tc.query, resp.Results[0].ID, fwExactTopicID, resp.Results)
			}
			if resp.Results[0].ScoreSource != "topic_key_exact" {
				t.Fatalf("SearchDetailed(%q) top score_source=%q, want topic_key_exact", tc.query, resp.Results[0].ScoreSource)
			}
			if !resultHasID(resp.Results, fwTitleOnlyID) {
				t.Fatalf("SearchDetailed(%q) missed fullwidth title-only id=%d (results=%+v)", tc.query, fwTitleOnlyID, resp.Results)
			}
		})
	}
}

func TestB402_OffsetPaginationConsistentWithNFKCMerge(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("b402-page", "pageproj", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	wantIDs := make(map[int64]bool)
	for i := 1; i <= 6; i++ {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "b402-page", Project: "pageproj", Scope: "project", Type: "note",
			Title:   fmt.Sprintf("ASCII Note %d", i),
			Content: fmt.Sprintf("Body %d discusses pagetoken in detail", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		wantIDs[id] = true
	}
	for i := 1; i <= 2; i++ {
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "b402-page", Project: "pageproj", Scope: "project", Type: "note",
			Title:   fmt.Sprintf("ＦＷ Note %d", i),
			Content: fmt.Sprintf("Body %d discusses ｐａｇｅｔｏｋｅｎ in fullwidth", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		wantIDs[id] = true
	}

	seen := make(map[int64]bool)
	for offset := 0; offset < 10; offset += 2 {
		page, err := s.Search("pagetoken", SearchOptions{
			Project: "pageproj", Limit: 2, Offset: offset, DeferRecallTracking: true,
		})
		if err != nil {
			t.Fatalf("Search offset=%d: %v", offset, err)
		}
		for _, r := range page {
			if seen[r.ID] {
				t.Fatalf("duplicate id=%d at offset=%d", r.ID, offset)
			}
			seen[r.ID] = true
		}
		if offset == 8 && len(page) != 0 {
			t.Fatalf("expected empty page past end at offset=%d, got %d", offset, len(page))
		}
	}
	if len(seen) != len(wantIDs) {
		t.Fatalf("paginated search returned %d unique rows, want %d (seen=%v want=%v)", len(seen), len(wantIDs), seen, wantIDs)
	}
	for id := range wantIDs {
		if !seen[id] {
			t.Fatalf("paginated search dropped id=%d", id)
		}
	}
}

func TestB402_NonASCIIPartialIndexUsedByQueryPlanner(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("b402-idx", "idxproj", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	// Insert 500 pure ASCII observations so SQLite's planner has realistic stats.
	if _, err := s.db.Exec(`
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<500)
		INSERT INTO observations(sync_id, session_id, type, memory_class, title, content, project, scope, normalized_hash)
		SELECT 'ascii-'||i, 'b402-idx', 'note', 'project', 'ASCII title '||i, 'ASCII body '||i, 'idxproj', 'project', 'ascii-hash-'||i
		FROM n
	`); err != nil {
		t.Fatal(err)
	}

	checkPlan := func(stage string) {
		t.Helper()
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN
			SELECT 1 FROM observations
			WHERE deleted_at IS NULL AND archived_at IS NULL
				AND (length(CAST(title AS BLOB)) > length(title)
					OR length(CAST(content AS BLOB)) > length(content)
					OR length(CAST(ifnull(topic_key, '') AS BLOB)) > length(ifnull(topic_key, '')))
			LIMIT 1`)
		if err != nil {
			t.Fatalf("%s EXPLAIN QUERY PLAN: %v", stage, err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		joined := strings.Join(details, " | ")
		if !strings.Contains(joined, "idx_obs_non_ascii") {
			t.Fatalf("%s: expected query plan to use idx_obs_non_ascii, got: %s", stage, joined)
		}
	}

	if s.hasNonASCIIObservations() {
		t.Fatalf("hasNonASCIIObservations()=true on pure ASCII DB")
	}
	checkPlan("pre-ANALYZE pure ASCII")
	if _, err := s.db.Exec("ANALYZE"); err != nil {
		t.Fatal(err)
	}
	checkPlan("post-ANALYZE pure ASCII")

	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "b402-idx", Project: "idxproj", Scope: "project", Type: "note",
		Title: "ＡＰＩ", Content: "Fullwidth entry",
	}); err != nil {
		t.Fatal(err)
	}
	if !s.hasNonASCIIObservations() {
		t.Fatalf("hasNonASCIIObservations()=false after adding non-ASCII row")
	}
	if _, err := s.db.Exec("ANALYZE"); err != nil {
		t.Fatal(err)
	}
	checkPlan("post-ANALYZE with non-ASCII row")

	// Verify migrate() upgrades an older (id) idx_obs_non_ascii definition in-place.
	if _, err := s.db.Exec(`
		DROP INDEX idx_obs_non_ascii;
		CREATE INDEX idx_obs_non_ascii ON observations(id)
			WHERE deleted_at IS NULL AND archived_at IS NULL
				AND (length(CAST(title AS BLOB)) > length(title)
					OR length(CAST(content AS BLOB)) > length(content)
					OR length(CAST(ifnull(topic_key, '') AS BLOB)) > length(ifnull(topic_key, '')));
	`); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(); err != nil {
		t.Fatalf("migrate() failed to upgrade idx_obs_non_ascii: %v", err)
	}
	checkPlan("after migrate() upgrade from (id) index")
}

func TestAudit3P3_FullwidthORAndNOTAreLiteralTerms(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("audit3-p3", "opproj", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	add := func(path, title, content, abstract string) int64 {
		t.Helper()
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "audit3-p3", Project: "opproj", Scope: "project", Type: "decision",
			MemoryClass: MemoryClassProject, MemoryPath: path, Title: title, Content: content, Abstract: abstract,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	alphaOnly := add("project/ops/a", "Alpha Only", "alpha standalone record without other branch", "alpha node summary")
	betaOnly := add("project/ops/b", "Beta Only", "beta standalone record without first branch", "beta node summary")
	alphaBeta := add("project/ops/ab", "Alpha Beta", "alpha and beta together without negation word", "alpha beta node summary")
	alphaNotBeta := add("project/ops/anb", "Alpha Not Beta", "alpha not beta literal phrase present", "alpha not beta node summary")
	fwAlphaNotBeta := add("project/ops/fwanb", "Alpha Fullwidth NOT Beta", "alpha ＮＯＴ beta fullwidth literal", "alpha ＮＯＴ beta node summary")
	cjkPoolOnly := add("project/ops/cjk1", "池单独", "连接池配置说明", "池 摘要")
	cjkTokenOnly := add("project/ops/cjk2", "令牌单独", "鉴权令牌配置说明", "令牌 摘要")
	cjkPoolNotToken := add("project/ops/cjk3", "池与令牌", "池 not 令牌 同时出现", "池 not 令牌 摘要")
	fwAPI := add("project/ops/api", "ＡＰＩ Guide", "ＡＰＩ endpoint documentation", "ＡＰＩ 节点")
	fwVPN := add("project/ops/vpn", "ＶＰＮ Guide", "ＶＰＮ tunnel documentation", "ＶＰＮ 节点")

	for _, strategy := range []string{SearchStrategyFlat, SearchStrategyHierarchical} {
		t.Run("fullwidth_OR_stays_literal_AND/"+strategy, func(t *testing.T) {
			resp, err := s.SearchDetailed("alpha ＯＲ beta", SearchOptions{
				Project: "opproj", Strategy: strategy, Limit: 20,
			})
			if err != nil {
				t.Fatalf("SearchDetailed: %v", err)
			}
			if resultHasID(resp.Results, alphaOnly) || resultHasID(resp.Results, betaOnly) {
				t.Fatalf("fullwidth ＯＲ triggered disjunction in %s: results=%+v", strategy, resp.Results)
			}
			if !resultHasID(resp.Results, alphaBeta) {
				t.Fatalf("fullwidth ＯＲ missed combined alpha+beta row in %s: results=%+v", strategy, resp.Results)
			}
		})

		t.Run("fullwidth_NOT_stays_literal_term/"+strategy, func(t *testing.T) {
			resp, err := s.SearchDetailed("alpha ＮＯＴ beta", SearchOptions{
				Project: "opproj", Strategy: strategy, Limit: 20,
			})
			if err != nil {
				t.Fatalf("SearchDetailed: %v", err)
			}
			if resultHasID(resp.Results, alphaOnly) {
				t.Fatalf("fullwidth ＮＯＴ triggered exclusion and matched alpha-only row in %s: results=%+v", strategy, resp.Results)
			}
			if resultHasID(resp.Results, alphaBeta) {
				t.Fatalf("fullwidth ＮＯＴ matched row missing literal 'not' in %s: results=%+v", strategy, resp.Results)
			}
			if !resultHasID(resp.Results, alphaNotBeta) || !resultHasID(resp.Results, fwAlphaNotBeta) {
				t.Fatalf("fullwidth ＮＯＴ missed literal 'alpha not beta' rows in %s: results=%+v", strategy, resp.Results)
			}
		})

		t.Run("ascii_OR_and_NOT_still_work_with_fullwidth_terms/"+strategy, func(t *testing.T) {
			orResp, err := s.SearchDetailed("ＡＰＩ OR ＶＰＮ", SearchOptions{
				Project: "opproj", Strategy: strategy, Limit: 20,
			})
			if err != nil {
				t.Fatalf("SearchDetailed(OR): %v", err)
			}
			if !resultHasID(orResp.Results, fwAPI) || !resultHasID(orResp.Results, fwVPN) {
				t.Fatalf("ASCII OR with fullwidth terms missed expected rows in %s: results=%+v", strategy, orResp.Results)
			}

			notResp, err := s.SearchDetailed("alpha NOT beta", SearchOptions{
				Project: "opproj", Strategy: strategy, Limit: 20,
			})
			if err != nil {
				t.Fatalf("SearchDetailed(NOT): %v", err)
			}
			if !resultHasID(notResp.Results, alphaOnly) || resultHasID(notResp.Results, alphaBeta) || resultHasID(notResp.Results, alphaNotBeta) {
				t.Fatalf("ASCII NOT failed in %s: results=%+v", strategy, notResp.Results)
			}

			mixedResp, err := s.SearchDetailed("alpha ＯＲ beta NOT fullwidth", SearchOptions{
				Project: "opproj", Strategy: strategy, Limit: 20,
			})
			if err != nil {
				t.Fatalf("SearchDetailed(mixed): %v", err)
			}
			if resultHasID(mixedResp.Results, alphaOnly) || resultHasID(mixedResp.Results, fwAlphaNotBeta) {
				t.Fatalf("mixed fullwidth ＯＲ + ASCII NOT leaked wrong rows in %s: results=%+v", strategy, mixedResp.Results)
			}
			if !resultHasID(mixedResp.Results, alphaBeta) || !resultHasID(mixedResp.Results, alphaNotBeta) {
				t.Fatalf("mixed fullwidth ＯＲ + ASCII NOT missed expected rows in %s: results=%+v", strategy, mixedResp.Results)
			}
		})
	}

	t.Run("cjk_single_char_fullwidth_OR_NOT_and_preview", func(t *testing.T) {
		orRes, err := s.SearchPreview("池 ＯＲ 令牌", SearchOptions{Project: "opproj", Limit: 20})
		if err != nil {
			t.Fatalf("SearchPreview(池 ＯＲ 令牌): %v", err)
		}
		if resultHasID(orRes, cjkPoolOnly) || resultHasID(orRes, cjkTokenOnly) || !resultHasID(orRes, cjkPoolNotToken) {
			t.Fatalf("CJK fullwidth ＯＲ triggered disjunction: %+v", orRes)
		}

		notRes, err := s.SearchPreview("池 ＮＯＴ 令牌", SearchOptions{Project: "opproj", Limit: 20})
		if err != nil {
			t.Fatalf("SearchPreview(池 ＮＯＴ 令牌): %v", err)
		}
		if resultHasID(notRes, cjkPoolOnly) || !resultHasID(notRes, cjkPoolNotToken) {
			t.Fatalf("CJK fullwidth ＮＯＴ triggered exclusion: %+v", notRes)
		}
	})

	t.Run("compat_variants_direct_Search_and_explain_empty", func(t *testing.T) {
		for _, q := range []string{"alpha ＯＲ beta", "alpha OＲ beta", "alpha \U0001d40e\U0001d411 beta"} {
			res, err := s.Search(q, SearchOptions{Project: "opproj", Limit: 20, DeferRecallTracking: true})
			if err != nil {
				t.Fatalf("Search(%q): %v", q, err)
			}
			if resultHasID(res, alphaOnly) || resultHasID(res, betaOnly) || !resultHasID(res, alphaBeta) {
				t.Fatalf("compat OR %q triggered disjunction: %+v", q, res)
			}
		}
		for _, q := range []string{"alpha ＮＯＴ beta", "alpha ＮOT beta", "alpha \U0001d40d\U0001d40e\U0001d413 beta"} {
			res, err := s.Search(q, SearchOptions{Project: "opproj", Limit: 20, DeferRecallTracking: true})
			if err != nil {
				t.Fatalf("Search(%q): %v", q, err)
			}
			if resultHasID(res, alphaOnly) || resultHasID(res, alphaBeta) || !resultHasID(res, alphaNotBeta) {
				t.Fatalf("compat NOT %q triggered exclusion: %+v", q, res)
			}
		}
		// explain_empty must not reinterpret fullwidth ＮＯＴ as exclusion and match alphaOnly.
		resp, err := s.SearchDetailed("alpha ＮＯＴ missingtoken", SearchOptions{
			Project: "opproj", Limit: 20, ExplainEmpty: true,
		})
		if err != nil {
			t.Fatalf("SearchDetailed(explain_empty): %v", err)
		}
		if len(resp.Results) != 0 {
			t.Fatalf("expected 0 results for 'alpha ＮＯＴ missingtoken', got %+v", resp.Results)
		}
		if resp.EmptyExplanation == nil {
			t.Fatalf("expected EmptyExplanation for empty search")
		}
		if len(resp.EmptyExplanation.Stages) == 0 || resp.EmptyExplanation.Stages[0].Input != 0 {
			t.Fatalf("explain_empty lexical_sample misinterpreted fullwidth ＮＯＴ as operator: %+v", resp.EmptyExplanation)
		}
	})
}
