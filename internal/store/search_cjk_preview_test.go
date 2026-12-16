package store

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestCJKPreviewCacheInvalidatesLocalAndExternalWrites(t *testing.T) {
	dir := t.TempDir()
	s, err := New(FallbackConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateSession("cache", "cache", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddObservation(AddObservationParams{SessionID: "cache", Project: "cache", Type: "decision", Title: "中文缓存旧值", Content: "预览缓存一致性"})
	if err != nil {
		t.Fatal(err)
	}
	opts := SearchOptions{Project: "cache", Limit: 10}
	if got, err := s.SearchPreview("中文", opts); err != nil || !resultHasID(got, id) {
		t.Fatalf("initial preview: %v %v", got, err)
	}
	if _, err := s.DB().Exec("UPDATE observations SET title='中文缓存本地更新' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	got, err := s.SearchPreview("更新", opts)
	if err != nil || !resultHasID(got, id) {
		t.Fatalf("same-connection write did not invalidate cache: %v %v", got, err)
	}
	other, err := New(FallbackConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.DB().Exec("UPDATE observations SET title='中文缓存外部提交' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	got, err = s.SearchPreview("外部", opts)
	if err != nil || !resultHasID(got, id) {
		t.Fatalf("external commit did not invalidate cache: %v %v", got, err)
	}
	got, err = s.SearchPreview("外部", SearchOptions{Project: "some-other-project", Limit: 10})
	if err != nil || resultHasID(got, id) {
		t.Fatalf("cache crossed project scope: %v %v", got, err)
	}
}

func TestCJKPreviewCacheReadOnlyFiltersAndConnectionReplacement(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("cache", "cache", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		_, err := s.AddObservation(AddObservationParams{SessionID: "cache", Project: "cache", Type: "decision", Title: fmt.Sprintf("缓存一致性 %d", i), Content: strings.Repeat("缓存", i+1)})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB().Exec("UPDATE observations SET type='architecture',memory_path='some/path',created_at='2025-01-01 00:00:00' WHERE id=(SELECT min(id) FROM observations)"); err != nil {
		t.Fatal(err)
	}
	cfg := FallbackConfig(s.DataDirectory())
	cfg.ReadOnly = true
	ro, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	cases := []SearchOptions{
		{Project: "cache", Limit: 2}, {Project: "cache", Limit: 4, Offset: 1},
		{Project: "cache", Type: "architecture"}, {Project: "cache", Profile: "semantic"},
		{Project: "cache", Since: "2026-01-01"}, {Project: "cache", Until: "2026-01-01"},
		{Project: "cache", RootPath: "project/cache"}, {Project: "cache", IncludeStale: true}, {Project: "cache", Scope: "personal"},
	}
	for _, opts := range cases {
		first, err := ro.SearchPreview("缓存", opts)
		if err != nil {
			t.Fatal(err)
		}
		old := ro.cjkPreview.index
		second, err := ro.SearchPreview("缓存", opts)
		if err != nil {
			t.Fatal(err)
		}
		if old == nil || ro.cjkPreview.index != old {
			t.Fatal("unchanged corpus rebuilt")
		}
		if !reflect.DeepEqual(first, second) {
			t.Fatalf("warm result/rank changed for %+v", opts)
		}
		ro.cjkPreview.index.Close()
		ro.cjkPreview.index = nil
		cold, err := ro.SearchPreview("缓存", opts)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(first, cold) {
			t.Fatalf("filtered cached result/rank changed for %+v", opts)
		}
	}
	ro.DB().SetMaxIdleConns(0)
	old := ro.cjkPreview.index
	if _, err := ro.SearchPreview("缓存", SearchOptions{Project: "cache"}); err != nil {
		t.Fatal(err)
	}
	if old == ro.cjkPreview.index {
		t.Fatal("replacement connection reused old counters")
	}
	var exists int
	if err := s.DB().QueryRow("SELECT count(*) FROM sqlite_master WHERE name='observations_cjk_fts'").Scan(&exists); err != nil || exists != 0 {
		t.Fatalf("preview wrote persistent projection: %d %v", exists, err)
	}
}

func TestCJKPreviewCacheInvalidatesVisibilityAndOrder(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("cache", "cache", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := s.AddObservation(AddObservationParams{SessionID: "cache", Project: "cache", Type: "decision", Title: fmt.Sprintf("缓存 %d", i), Content: "缓存"}); err != nil {
			t.Fatal(err)
		}
	}
	opts := SearchOptions{Project: "cache", Limit: 10}
	for _, sql := range []string{
		"UPDATE observations SET pinned=1 WHERE id=1",
		"UPDATE observations SET last_recall_at='2099-01-01 00:00:00' WHERE id=2",
		"UPDATE observations SET stale_at='2026-01-01 00:00:00',summary_state='stale' WHERE id=1",
		"UPDATE observations SET archived_at='2026-01-01 00:00:00' WHERE id=2",
		"DELETE FROM observations WHERE id=3",
	} {
		if _, err := s.SearchPreview("缓存", opts); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().Exec(sql); err != nil {
			t.Fatal(err)
		}
		warm, err := s.SearchPreview("缓存", opts)
		if err != nil {
			t.Fatal(err)
		}
		s.cjkPreview.index.Close()
		s.cjkPreview.index = nil
		cold, err := s.SearchPreview("缓存", opts)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(warm, cold) {
			t.Fatalf("write left stale cache: %s", sql)
		}
	}
}

func TestCJKIndexedSupplementMatchesLegacyCandidateScan(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("opt", "opt", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	texts := []string{"连接池 pgxpool", "池 令牌", "连接池 pgxpooler", "池 Café", "池 ＰＧＸＰＯＯＬ", "池 ㍍", "令牌", "池连接令牌", "池 token/cache", "池 é", "池 OR é", "池 OR pgx"}
	// Exceed the bounded supplement scan with substring false positives,
	// exact matches and different title scores to exercise truncation order.
	for i := 0; i < 220; i++ {
		texts = append(texts, texts[i%12])
	}
	for i, text := range texts {
		if _, err := s.AddObservation(AddObservationParams{SessionID: "opt", Project: "opt", Type: "decision", Title: fmt.Sprint(i), Content: text}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Search("池", SearchOptions{Project: "opt", DeferRecallTracking: true}); err != nil {
		t.Fatal(err)
	}
	original := s.hooks.queryIt
	for _, q := range []string{"池", "罕", "池 pgxpool", "池 Café", "池 OR 令牌", "池 token/cache", "池 ㍍", "池 é", "池 OR é", "池 OR pgx"} {
		for _, mode := range []string{"all", "any"} {
			tx, err := s.DB().Begin()
			if err != nil {
				t.Fatal(err)
			}
			opts := SearchOptions{Project: "opt", Limit: 20, MatchMode: mode}
			indexed, err := s.searchSingleCJKIndexedSupplementTx(tx, nil, q, nil, opts, 20, nil)
			if err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
			s.hooks.queryIt = func(db queryer, sql string, args ...any) (rowScanner, error) {
				if start := strings.Index(sql, "o.id IN ("); start >= 0 {
					end := strings.Index(sql[start:], ") AND o.deleted_at")
					sql = sql[:start] + sql[start+end+6:]
					args = args[1:]
				}
				return original(db, sql, args...)
			}
			legacy, err := s.searchSingleCJKIndexedSupplementTx(tx, nil, q, nil, opts, 20, nil)
			s.hooks.queryIt = original
			tx.Rollback()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(indexed, legacy) {
				t.Fatalf("indexed supplement changed %q/%s: indexed=%v legacy=%v", q, mode, indexed, legacy)
			}
		}
	}
}

func TestCJKPreviewConcurrentReaders(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("cache", "cache", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddObservation(AddObservationParams{SessionID: "cache", Project: "cache", Type: "decision", Title: "缓存并发", Content: "中文缓存"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if _, err := s.SearchPreview("缓存", SearchOptions{Project: "cache"}); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
}
