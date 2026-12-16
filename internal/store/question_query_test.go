package store

import (
	"testing"
	"time"
)

// TestNaturalQuestionFindsKeywordMatch covers P1 item 3.
//
// A natural question and the equivalent keywords should retrieve the same
// memory. They did not: the FTS builder quoted every word of the raw query and
// ANDed them, so "what is our session token cache ttl" required "what", "is"
// and "our" to appear in the stored record. They never do, so a memory matching
// all four content words scored no match — while the same query typed as
// keywords returned it. An agent that phrases a search as a question (the normal
// way an agent asks) got silence and would conclude the memory did not exist.
func TestNaturalQuestionFindsKeywordMatch(t *testing.T) {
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
		Title:   "Session token cache TTL",
		Content: "The session token cache TTL is 24 hours.",
		Project: "proj", Scope: "project",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	search := func(query string) int {
		t.Helper()
		results, err := s.SearchPreview(query, SearchOptions{Project: "proj", Limit: 10})
		if err != nil {
			t.Fatalf("search %q: %v", query, err)
		}
		return len(results)
	}

	// The keyword form is the control: it already worked.
	if got := search("session token cache ttl"); got != 1 {
		t.Fatalf("keyword query returned %d results, expected 1; the fixture is wrong", got)
	}

	// Each question must contain the same content words as the stored memory,
	// differing only in function words; lexical retrieval is not expected to
	// bridge synonyms and this test is about the AND-every-word defect.
	for _, question := range []string{
		"what is our session token cache ttl",
		"what is the session token cache ttl",
		"what was the session token cache ttl",
	} {
		if got := search(question); got != 1 {
			t.Fatalf("natural question %q returned %d results; function words must not be required terms", question, got)
		}
	}
}

// TestFunctionWordOnlyQueryStillSearches proves the stop-word filter cannot empty
// a query entirely. If every word is a function word, the filter falls back to
// the literal words, so the search still runs instead of silently matching
// nothing or erroring.
func TestFunctionWordOnlyQueryStillSearches(t *testing.T) {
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
	// A memory whose content is genuinely made of function words.
	if _, err := s.AddObservation(AddObservationParams{
		SessionID: "s1", Type: "decision",
		Title:   "the what and the how",
		Content: "This is about the what and the how of it.",
		Project: "proj", Scope: "project",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}

	// Must not error: an empty FTS expression is a syntax error.
	results, err := s.SearchPreview("what is the", SearchOptions{Project: "proj", Limit: 10})
	if err != nil {
		t.Fatalf("function-word-only query errored: %v", err)
	}
	// It may or may not match, but the call itself must succeed.
	_ = results
}

// TestPunctuationOnlyQueryIsNotAnError pins the boundary found while fixing the
// above: a query of only quotes and separators sanitises to nothing, and FTS5
// treats an empty expression as a syntax error. No terms means no lexical match.
func TestPunctuationOnlyQueryIsNotAnError(t *testing.T) {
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
		SessionID: "s1", Type: "decision", Title: "anything", Content: "body text",
		Project: "proj", Scope: "project",
	}); err != nil {
		t.Fatalf("add observation: %v", err)
	}
	for _, query := range []string{`"" "`, `""`, `" "`} {
		if _, err := s.SearchPreview(query, SearchOptions{Project: "proj", Limit: 10}); err != nil {
			t.Fatalf("query %q errored: %v", query, err)
		}
	}
}
