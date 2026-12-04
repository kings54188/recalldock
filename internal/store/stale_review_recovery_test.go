package store

import (
	"testing"
)

// TestContentUpdateDoesNotHideMemoryForever covers P1 item 1, the most damaging
// retrieval defect in the audit.
//
// When a memory's content changes but its abstract/overview do not, the store
// marks the summary stale and sets stale_at. Retrieval excludes stale rows by
// default, which is reasonable: a summary that no longer matches its content
// should not be presented as authoritative.
//
// The defect is that the documented recovery action did not recover anything.
// MarkReviewed only moves review_after; it never clears stale_at or
// summary_state, so the memory stayed invisible to default search no matter how
// many times an operator marked it reviewed. From the outside, editing a memory
// made it disappear permanently, and the CLI reported success.
func TestContentUpdateDoesNotHideMemoryForever(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s1", "proj", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}
	id, err := s.AddObservation(AddObservationParams{
		SessionID: "s1",
		Type:      "decision",
		Title:     "cache ttl",
		Content:   "Cache TTL is 300 seconds.",
		Project:   "proj",
		Scope:     "project",
		Abstract:  "Cache TTL policy",
		Overview:  "TTL is 300 seconds.",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}

	findable := func(t *testing.T) int {
		t.Helper()
		results, err := s.SearchPreview("cache ttl", SearchOptions{Project: "proj", Limit: 10})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		return len(results)
	}
	if got := findable(t); got != 1 {
		t.Fatalf("fresh memory not retrievable: got %d results", got)
	}

	// Update only the content; the abstract stays, so the store marks the summary
	// stale because it can no longer be trusted to describe the new content.
	if _, err := s.UpdateObservation(id, UpdateObservationParams{Content: strPtr("Cache TTL is now 600 seconds.")}); err != nil {
		t.Fatalf("update: %v", err)
	}

	// Default retrieval hides it. That part is intended.
	if got := findable(t); got != 0 {
		t.Fatalf("stale memory should be hidden from default search, got %d results", got)
	}

	// The documented recovery action must actually recover it.
	if err := s.MarkReviewed(id); err != nil {
		t.Fatalf("mark reviewed: %v", err)
	}
	if got := findable(t); got != 1 {
		t.Fatalf("memory is still hidden after an explicit review; MarkReviewed must clear the stale summary state it is meant to resolve, got %d results", got)
	}
}

// TestReviewClearsStaleOnlyWhenStateWasStale pins the boundary of the fix above:
// reviewing must clear a staleness that the review was meant to resolve, and
// must not clear state for a memory whose content genuinely says something the
// summary contradicts. In this store both are represented by the same stale
// marker, so the rule is: review clears it, and a later content change sets it
// again. This test asserts the second half.
func TestReviewClearsStaleOnlyWhenStateWasStale(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateSession("s1", "proj", t.TempDir()); err != nil {
		t.Fatalf("create session: %v", err)
	}
	id, err := s.AddObservation(AddObservationParams{
		SessionID: "s1", Type: "decision", Title: "retry policy",
		Content: "Retries use exponential backoff.", Project: "proj", Scope: "project",
		Abstract: "Retry policy", Overview: "Exponential backoff.",
	})
	if err != nil {
		t.Fatalf("add observation: %v", err)
	}
	if _, err := s.UpdateObservation(id, UpdateObservationParams{Content: strPtr("Retries now use linear backoff with a cap.")}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := s.MarkReviewed(id); err != nil {
		t.Fatalf("mark reviewed: %v", err)
	}
	// After review it is retrievable again.
	results, err := s.SearchPreview("retry policy", SearchOptions{Project: "proj", Limit: 10})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("reviewed memory not retrievable: %d results", len(results))
	}

	// A further content edit stales it again: review is not a blanket immunity.
	if _, err := s.UpdateObservation(id, UpdateObservationParams{Content: strPtr("Retries now use a circuit breaker.")}); err != nil {
		t.Fatalf("second update: %v", err)
	}
	results, err = s.SearchPreview("retry policy", SearchOptions{Project: "proj", Limit: 10})
	if err != nil {
		t.Fatalf("search after second update: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("a second content change should mark the summary stale again, got %d results", len(results))
	}
}

// strPtr is a local helper so these cases read as one-liners.
func strPtr(v string) *string { return &v }
