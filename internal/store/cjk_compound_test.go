package store

import (
	"testing"
	"time"
)

// TestCJKCompoundMatchesAcrossWordBoundary covers P1 item 4.
//
// The CJK index stores 2- and 3-grams of each contiguous Han run, and runs are
// split at punctuation and script changes. A query compound that spans such a
// break therefore has no continuous indexed sequence: 数据库，备份 in the stored
// text indexes 数据/据库 and 备份, but never the crossing pair 库备. The query
// expression required every bigram, so 数据库备份 matched nothing, while 数据库
// alone and 备份 alone each matched — the exact signature of an over-strict
// conjunction rather than a missing document.
func TestCJKCompoundMatchesAcrossWordBoundary(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.DedupeWindow = time.Hour
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if err := s.CreateSession("s1", "proj", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}
	// Two real words separated by punctuation, so no crossing bigram exists.
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1", Type: "decision",
		Title:   "运维规定",
		Content: "数据库，备份，都必须走在线流程。",
		Project: "proj", Scope: "project",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	search := func(query string) int {
		t.Helper()
		results, err := s.Search(query, SearchOptions{Project: "proj", Limit: 10})
		if err != nil {
			t.Fatalf("search %q: %v", query, err)
		}
		return len(results)
	}

	// Both halves match on their own; that is the control that proves the corpus
	// really contains these words.
	if got := search("数据库"); got != 1 {
		t.Fatalf("数据库 returned %d results, expected 1", got)
	}
	if got := search("备份"); got != 1 {
		t.Fatalf("备份 returned %d results, expected 1", got)
	}
	// The compound must match too, even though its crossing bigram is absent.
	if got := search("数据库备份"); got != 1 {
		t.Fatalf("数据库备份 returned %d results; a compound spanning a word break must still match when both words are present", got)
	}
}

// TestCJKCompoundKeepsPrecision proves the relaxation above did not turn the CJK
// path into a bag of characters: an unrelated compound must still not match.
func TestCJKCompoundKeepsPrecision(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.DedupeWindow = time.Hour
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if err := s.CreateSession("s1", "proj", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1", Type: "decision",
		Title:   "运维规定",
		Content: "数据库，备份，都必须走在线流程。",
		Project: "proj", Scope: "project",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	for _, unrelated := range []string{"完全无关词组", "部署流水线", "监控告警"} {
		results, err := s.Search(unrelated, SearchOptions{Project: "proj", Limit: 10})
		if err != nil {
			t.Fatalf("search %q: %v", unrelated, err)
		}
		if len(results) != 0 {
			t.Fatalf("unrelated compound %q returned %d results; the CJK relaxation lost precision", unrelated, len(results))
		}
	}
}
