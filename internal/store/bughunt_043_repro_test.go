package store

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestB301_HierarchicalExplicitNotAndOr(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("b301", "bughunt3", "/tmp/bughunt3"); err != nil {
		t.Fatal(err)
	}
	add := func(path, title, content, abstract, topic string) int64 {
		t.Helper()
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "b301", Project: "bughunt3", Scope: "project", Type: "decision",
			MemoryClass: MemoryClassProject, MemoryPath: path, Title: title, Content: content,
			Abstract: abstract, TopicKey: topic,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	// The clean observation is found only via its hierarchy summary.
	clean := add("project/cache/clean", "Cache policy", "stable tiering guide", "Hierarchyonlycachemarker stable cache policy", "")
	poison := add("project/cache/poison", "Cache policy poisonmarker", "Hierarchyonlycachemarker poisonmarker", "Hierarchyonlycachemarker poisonmarker", "")
	mysql := add("project/db/mysql", "Backup policy", "daily snapshot", "MySQL backup policy", "")
	pg := add("project/db/postgres", "PostgreSQL policy", "PostgreSQL policy", "PostgreSQL access policy", "")
	key := add("project/db/topic", "Pool setting", "Connection pool defaults", "Pool defaults", "连接池")

	resp, err := s.SearchDetailed("Hierarchyonlycachemarker NOT poisonmarker", SearchOptions{
		Project: "bughunt3", Strategy: SearchStrategyHierarchical, Limit: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StrategyUsed != SearchStrategyHierarchical {
		t.Fatalf("strategy=%q, want hierarchical", resp.StrategyUsed)
	}
	if !resultHasID(resp.Results, clean) || resultHasID(resp.Results, poison) {
		t.Fatalf("hierarchy NOT mismatch: clean=%d poison=%d results=%+v", clean, poison, resp.Results)
	}

	for _, q := range []string{"PostgreSQL OR MySQL NOT RS256", "PostgreSQL NOT RS256 OR MySQL"} {
		r, err := s.SearchDetailed(q, SearchOptions{Project: "bughunt3", Strategy: SearchStrategyHierarchical, Limit: 20})
		if err != nil {
			t.Fatalf("SearchDetailed(%q): %v", q, err)
		}
		if r.StrategyUsed != SearchStrategyHierarchical {
			t.Errorf("%q strategy=%q", q, r.StrategyUsed)
		}
		if !resultHasID(r.Results, mysql) || !resultHasID(r.Results, pg) {
			t.Errorf("%q should retain both positive OR branches, got %+v", q, r.Results)
		}
	}

	// The flat FTS result must retain exact-topic scoring after stripping NOT.
	r, err := s.SearchDetailed("连接池 NOT 令牌", SearchOptions{Project: "bughunt3", Strategy: SearchStrategyHierarchical, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range r.Results {
		if result.ID == key && result.ScoreSource != "topic_key_exact" {
			t.Errorf("topic exact score_source=%q", result.ScoreSource)
		}
	}
	if !resultHasID(r.Results, key) {
		t.Fatalf("topic-key match %d missing: %+v", key, r.Results)
	}
}

func TestB301_HierarchicalNotExcludesMemoryPath(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("hierarchy-not-path", "bughunt3", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	_, err := s.AddObservation(AddObservationParams{
		SessionID: "hierarchy-not-path", Project: "bughunt3", Scope: "project", Type: "decision",
		MemoryClass: MemoryClassProject, MemoryPath: "project/celestial/quartz",
		Title: "Celestial archive", Content: "cobalt policy",
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.SearchDetailed("cobalt NOT quartz", SearchOptions{
		Project: "bughunt3", Strategy: SearchStrategyHierarchical, Limit: 20, DeferRecallTracking: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 0 {
		t.Fatalf("hierarchy NOT must exclude matching memory_path, got %+v", resp.Results)
	}
}

func TestB301_DefaultOperatorBoundaries(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("operators", "bughunt3", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	add := func(path, text, abstract string) int64 {
		t.Helper()
		id, err := s.AddObservation(AddObservationParams{
			SessionID: "operators", Project: "bughunt3", Scope: "project", Type: "decision",
			MemoryClass: MemoryClassProject, MemoryPath: path, Title: text, Content: text, Abstract: abstract,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	onlyHierarchy := add("project/cache/summary", "Tiering guide", "Hierarchyonlycachemarker")
	cache := add("project/cache/main", "Hierarchyonlycachemarker NOT", "Hierarchyonlycachemarker")
	backup := add("project/backup/main", "Backupmarker", "Backupmarker")
	excluded := add("project/cache/old", "Hierarchyonlycachemarker poisonmarker", "Hierarchyonlycachemarker poisonmarker")

	for _, q := range []string{
		"Hierarchyonlycachemarker NOT", "Hierarchyonlycachemarker OR",
		"Hierarchyonlycachemarker NOT NOT poisonmarker", "Hierarchyonlycachemarker OR OR Backupmarker",
		"Hierarchyonlycachemarker OR NOT poisonmarker", "Hierarchyonlycachemarker NOT OR Backupmarker",
		"Hierarchyonlycachemarker OR NOT", "Hierarchyonlycachemarker NOT poisonmarker NOT",
		"Hierarchyonlycachemarker NOT poisonmarker OR", "Hierarchyonlycachemarker OR Backupmarker NOT",
		"OR Hierarchyonlycachemarker", "NOT Hierarchyonlycachemarker",
	} {
		t.Run(q, func(t *testing.T) {
			if pos, neg, ok := splitDefaultSearchClauses(q); ok || len(pos)+len(neg) != 0 {
				t.Errorf("accepted malformed clauses: positive=%v negative=%v", pos, neg)
			}
			opts := SearchOptions{Project: "bughunt3", Limit: 20, DeferRecallTracking: true}
			want, err := s.Search(q, opts)
			if err != nil {
				t.Fatal(err)
			}
			terms, _ := literalQueryTerms(q)
			for _, strategy := range []string{SearchStrategyFlat, SearchStrategyHierarchical} {
				opts.Strategy = strategy
				r, err := s.SearchDetailed(q, opts)
				if err != nil {
					t.Fatalf("%s: %v", strategy, err)
				}
				if r.StrategyUsed != SearchStrategyFlat || !slices.Equal(r.QueryTerms, terms) || resultHasID(r.Results, onlyHierarchy) {
					t.Errorf("%s: strategy=%s terms=%v hierarchy_added=%d, want flat with %v", strategy, r.StrategyUsed, r.QueryTerms, r.RecallSummary.HierarchyAdded, terms)
				}
				if len(r.Results) != len(want) {
					t.Errorf("%s: got %d results, want %d flat matches", strategy, len(r.Results), len(want))
				}
				for _, match := range want {
					if !resultHasID(r.Results, match.ID) {
						t.Errorf("%s: missing flat match %d", strategy, match.ID)
					}
				}
			}
		})
	}
	for _, strategy := range []string{SearchStrategyFlat, SearchStrategyHierarchical} {
		r, err := s.SearchDetailed("Hierarchyonlycachemarker OR Backupmarker NOT poisonmarker", SearchOptions{Project: "bughunt3", Strategy: strategy})
		if err != nil {
			t.Fatal(err)
		}
		if r.StrategyUsed != strategy || !resultHasID(r.Results, cache) || !resultHasID(r.Results, backup) ||
			resultHasID(r.Results, excluded) || resultHasID(r.Results, onlyHierarchy) != (strategy == SearchStrategyHierarchical) {
			t.Errorf("%s: valid OR/NOT mismatch: %+v", strategy, r.Results)
		}
	}
}

func TestB302_NFKCSearchIndexAndSubstringFallback(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("b302", "bughunt3", "/tmp/bughunt3"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		title, text string
		queries     []string
	}{
		{"Halfwidth", "ｻｰﾊﾞｰ ﾃｽﾄ ｶﾞｲﾄﾞ", []string{"ｻｰﾊﾞｰ", "ｻｰ", "ｰ", "ﾃｽﾄ", "ﾃｽ", "ﾃ", "ｶﾞｲﾄﾞ", "ｶﾞ"}},
		{"NFD", "がいど ずし", []string{"がいど", "が"}},
		{"Hangul compatibility", "ㄱㄴㄷ 테스트", []string{"ㄱㄴ", "ㄱ"}},
	}
	for i, tc := range cases {
		id, err := s.AddObservation(AddObservationParams{SessionID: "b302", Project: "bughunt3", Scope: "project", Type: "note", Title: tc.title, Content: tc.text})
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range tc.queries {
			t.Run(q, func(t *testing.T) {
				resp, err := s.SearchDetailed(q, SearchOptions{Project: "bughunt3", Strategy: SearchStrategyFlat, Limit: 20})
				if err != nil {
					t.Fatal(err)
				}
				if !resultHasID(resp.Results, id) {
					t.Fatalf("query %q missed synthetic case %d: %+v", q, i, resp.Results)
				}
			})
		}
	}
}

func TestB302_V2IndexUpgradeRebuildsNFKCAndKeepsSoftDeletesHidden(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("b302-upgrade", "bughunt3", "/tmp/bughunt3"); err != nil {
		t.Fatal(err)
	}
	activeID, err := s.AddObservation(AddObservationParams{SessionID: "b302-upgrade", Project: "bughunt3", Scope: "project", Type: "note", Title: "active", Content: "ｻｰﾊﾞｰ"})
	if err != nil {
		t.Fatal(err)
	}
	deletedID, err := s.AddObservation(AddObservationParams{SessionID: "b302-upgrade", Project: "bughunt3", Scope: "project", Type: "note", Title: "deleted", Content: "ｻｰﾊﾞｰ"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE observations SET deleted_at='2026-12-14 00:00:00' WHERE id=?", deletedID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DELETE FROM store_metadata WHERE key IN ('cjk_bm25_v2', 'cjk_bm25_v3'); INSERT INTO store_metadata(key,value) VALUES ('cjk_bm25_v2','ready');"); err != nil {
		t.Fatal(err)
	}
	resp, err := s.SearchDetailed("ｻｰ", SearchOptions{Project: "bughunt3", Strategy: SearchStrategyFlat, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if !resultHasID(resp.Results, activeID) {
		t.Fatalf("v2 index upgrade missed normalized active row %d: %+v", activeID, resp.Results)
	}
	if resultHasID(resp.Results, deletedID) {
		t.Fatalf("v2 index upgrade exposed soft-deleted row %d", deletedID)
	}
	var marker string
	if err := s.db.QueryRow("SELECT key FROM store_metadata WHERE key='cjk_bm25_v3'").Scan(&marker); err != nil {
		t.Fatalf("v3 marker missing after upgrade: %v", err)
	}
}

func TestB3_02_RejectSQLiteSymlinksBeforeOpen(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			t.Run(fmt.Sprintf("existing=%t/db%s", existing, suffix), func(t *testing.T) {
				dir := t.TempDir()
				cfg := FallbackConfig(dir)
				path := filepath.Join(dir, "recalldock.db")
				if suffix != "" {
					s, err := New(cfg)
					if err != nil {
						t.Fatal(err)
					}
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
				}
				target := filepath.Join(dir, "missing")
				if err := os.Symlink(target, path+suffix); err != nil {
					t.Skip(err)
				}
				cfg.RequireExisting = existing
				s, err := New(cfg)
				if s != nil {
					s.Close()
				}
				if err == nil || !strings.Contains(err.Error(), "symlink") {
					t.Errorf("want explicit symlink rejection, got %v", err)
				}
				if _, err := os.Lstat(target); !os.IsNotExist(err) {
					t.Errorf("unexpected target: %v", err)
				}
			})
		}
	}
}

func TestB3_02_PrivateDirectoryAliasKeepsCanonicalIdentity(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0775); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Skip(err)
	}
	s, err := New(FallbackConfig(alias))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.cfg.DataDir != canonicalDataDir(dir) {
		t.Fatalf("wrong data dir %q", s.cfg.DataDir)
	}
	info, err := os.Stat(dir)
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0700) {
		t.Fatalf("symlink target was not secured: %v %v", info, err)
	}
}

func TestB3_03_PrivateSQLiteModesOnCreateAndReopen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	dir := t.TempDir()
	cfg := FallbackConfig(dir)
	path := filepath.Join(dir, "recalldock.db")
	modes := map[string]os.FileMode{dir: 0700, path: 0600, path + "-wal": 0600, path + "-shm": 0600}
	check := func() {
		t.Helper()
		for name, want := range modes {
			info, err := os.Lstat(name)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != want {
				t.Errorf("%s mode %04o, want %04o", name, got, want)
			}
		}
	}
	first, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	check()
	for name, mode := range modes {
		if err := os.Chmod(name, mode|0077); err != nil {
			t.Fatal(err)
		}
	}
	cfg.RequireExisting = true
	second, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	check()
}

func TestB3_03_NoChmodThroughHardLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "recalldock.db")
	target := filepath.Join(dir, "other")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, path); err != nil {
		t.Skip(err)
	}
	s, err := New(FallbackConfig(dir))
	if s != nil {
		s.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "link") {
		t.Errorf("want link error, got %v", err)
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0644 {
		t.Fatalf("unexpected chmod: %v %v", info, err)
	}
}
