package opsstore

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// These tests pin three distinct error/observability gaps found in the Work
// recovery audit. They share a theme: the store used one error for several
// different situations, so an agent could not tell "fix your argument" from
// "that lane does not exist" from "that generation has no event", and had to
// probe generations blindly.

// TestHistoryMarksGenerationsThatCarryEvents covers P1 item 5.
//
// view=history returns a timeline of generations. It did not say which of them
// carry an event, so reading one specific event meant probing generations one by
// one: on a 25-generation lane with the event at generation 25 that was 10 wasted
// calls. has_event makes the timeline self-describing.
func TestHistoryMarksGenerationsThatCarryEvents(t *testing.T) {
	s, _ := openTestStore(t)
	root := t.TempDir()
	// Save creates generation 1. Append stores its event at the generation the
	// event produced, so an event appended at expected=1 lands at generation 2,
	// and a following Save produces generation 3 with no event.
	if _, err := s.Save(root, "lane", 0, fixture()); err != nil {
		t.Fatal(err)
	}
	event := Event{ID: "attempt-1", InputFingerprint: "fp-1", Status: "reported", Summary: "with event"}
	if _, err := s.Append(root, "lane", 1, event, Patch{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(root, "lane", 2, fixture()); err != nil {
		t.Fatal(err)
	}

	page, err := s.History(root, "lane", 0, 20)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	got := map[int64]bool{}
	for _, task := range page.Tasks {
		got[task.Generation] = task.HasEvent
	}
	// The event row references the generation it produced, which is 2.
	if !got[2] {
		t.Fatalf("the generation an event produced is not marked has_event; timeline cannot guide view=event: %+v", page.Tasks)
	}
	if got[3] {
		t.Fatalf("generation 3 has no event but was marked has_event: %+v", page.Tasks)
	}
	// The flag must be visible on the wire, not just in the struct.
	body, err := EncodeTasks(page, true)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !strings.Contains(string(body), `"has_event":true`) {
		t.Fatalf("has_event missing from encoded history; an agent reading JSON cannot use it: %s", body)
	}
}

// TestEventAndLaneErrorsAreDistinguishable covers P1 item 6.
//
// A wrong lane, a nonexistent generation, and a generation with no event all
// returned ErrNotFound. Event() on a real lane whose generation has no event
// reported "task not found; use work_find to select an exact root and lane" —
// advice that sends the caller to re-find a lane that was correct all along.
func TestEventAndLaneErrorsAreDistinguishable(t *testing.T) {
	s, _ := openTestStore(t)
	root := t.TempDir()
	if _, err := s.Save(root, "real-lane", 0, fixture()); err != nil {
		t.Fatal(err)
	}

	// A malformed lane is an argument error.
	if _, err := s.Read(root, "Bad Lane", 0); !errors.Is(err, ErrInvalidLane) {
		t.Fatalf("Read with a malformed lane = %v, want ErrInvalidLane", err)
	}
	if _, err := s.History(root, "lane/../escape", 0, 5); !errors.Is(err, ErrInvalidLane) {
		t.Fatalf("History with a traversal-shaped lane = %v, want ErrInvalidLane", err)
	}

	// A well-formed lane that does not exist is not an argument error.
	if _, err := s.Read(root, "missing-lane", 0); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidLane) {
		t.Fatalf("Read of a missing lane = %v, want ErrNotFound only", err)
	}

	// A real lane and real generation with no event must say so specifically.
	if _, err := s.Event(root, "real-lane", 1); !errors.Is(err, ErrNoEventAtGeneration) {
		t.Fatalf("Event at a generation without an event = %v, want ErrNoEventAtGeneration", err)
	}
	// And that error must not read like "your lane is wrong".
	if strings.Contains(ErrNoEventAtGeneration.Error(), "work_find") {
		t.Fatalf("ErrNoEventAtGeneration sends the caller back to lane discovery: %q", ErrNoEventAtGeneration.Error())
	}

	// A generation that does not exist is still a not-found, not a no-event.
	if _, err := s.Event(root, "real-lane", 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Event at a nonexistent generation = %v, want ErrNotFound", err)
	}
}

// TestAppendWithZeroExpectedIsNotACASConflict covers the bare-conflict variant.
//
// Append required expected >= 1 but reported ErrGeneration, whose message is
// "generation mismatch; reread before retry". A caller passing expected=0 was
// therefore told a concurrent writer had raced it, and would reread and retry
// forever against a lane that may not exist. It is an argument error.
func TestAppendWithZeroExpectedIsNotACASConflict(t *testing.T) {
	s, _ := openTestStore(t)
	root := t.TempDir()
	event := Event{ID: "e1", InputFingerprint: "fp", Status: "reported", Summary: "s"}

	_, err := s.Append(root, "lane", 0, event, Patch{})
	if err == nil {
		t.Fatal("Append with expected=0 should fail")
	}
	if errors.Is(err, ErrGeneration) {
		t.Fatalf("Append with expected=0 reported a CAS conflict (%v); it is an argument error, and the conflict message tells the caller to reread", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "expected") {
		t.Fatalf("error does not name the offending argument: %q", msg)
	}
	// It must point at the working alternative rather than at a retry loop.
	if !strings.Contains(msg, "checkpoint") {
		t.Fatalf("error does not offer the create-lane alternative: %q", msg)
	}

	// A genuine CAS conflict still reports ErrGeneration with both values.
	if _, err := s.Save(root, "lane", 0, fixture()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(root, "lane", 0, fixture()); !errors.Is(err, ErrGeneration) {
		t.Fatalf("a real stale generation = %v, want ErrGeneration", err)
	} else if !strings.Contains(err.Error(), "expected=0") || !strings.Contains(err.Error(), "current=1") {
		t.Fatalf("real CAS conflict should name expected and current: %v", err)
	}
}

// TestL1BudgetFallbackKeepsPlanFields covers P1 item 7, which is the highest
// data-loss risk in the recovery path.
//
// "Resume a task, then write progress" is the main flow. A checkpoint write
// replaces the whole record, so any field the resuming agent never saw is gone
// after the next write. The old L1 budget fallback dropped next and blockers
// silently — the agent then wrote back a checkpoint without them and the task
// plan was destroyed by the act of recovering it.
func TestL1BudgetFallbackKeepsPlanFields(t *testing.T) {
	// A snapshot far over the 2 KiB L1 budget.
	long := strings.Repeat("detail ", 900) // ~6.3 KiB
	snap := Snapshot{
		Root: "/tmp/root", Lane: "lane", ID: 1, Generation: 7,
		UpdatedAt:  "2026-01-01 00:00:00",
		Checkpoint: Checkpoint{},
	}
	snap.Checkpoint.Goal = "migrate the thing"
	snap.Checkpoint.Status = "blocked"
	snap.Checkpoint.Summary = long
	snap.Checkpoint.Next = []string{"run backfill", "switch traffic", "verify dashboards"}
	snap.Checkpoint.Blockers = []string{"waiting on schema owner", "needs a maintenance window"}
	snap.Checkpoint.Details = long

	body, err := EncodeSnapshot(snap, "l1")
	if err != nil {
		t.Fatalf("l1 encode: %v", err)
	}
	if len(body) > SummaryLimit {
		t.Fatalf("l1 exceeded its budget: %d > %d", len(body), SummaryLimit)
	}
	text := string(body)

	// The plan must survive in some form. Losing next entirely is the failure.
	if !strings.Contains(text, "backfill") && !strings.Contains(text, `"next_omitted"`) {
		t.Fatalf("L1 fallback dropped the next steps without saying so; a resuming agent would overwrite the plan: %s", text)
	}
	// Blockers are equally load-bearing when a task is stuck.
	if !strings.Contains(text, "schema owner") && !strings.Contains(text, `"blockers_omitted"`) {
		t.Fatalf("L1 fallback dropped the blockers without saying so: %s", text)
	}
	// Whatever was dropped must be counted, never silent.
	if strings.Contains(text, `"next":null`) {
		t.Fatalf("next is explicitly null, which a caller may write back: %s", text)
	}

	// Round-trip the dangerous case: a caller that writes back exactly what L1
	// returned must not lose the fields that were preserved.
	var decoded struct {
		Data struct {
			Next            []string `json:"next"`
			Blockers        []string `json:"blockers"`
			NextOmitted     int      `json:"next_omitted"`
			BlockersOmitted int      `json:"blockers_omitted"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(decoded.Data.Next) == 0 && decoded.Data.NextOmitted == 0 {
		t.Fatalf("neither next nor next_omitted present: %s", text)
	}
	if len(decoded.Data.Blockers) == 0 && decoded.Data.BlockersOmitted == 0 {
		t.Fatalf("neither blockers nor blockers_omitted present: %s", text)
	}
}

// TestL1SmallSnapshotIsUnchanged proves the fallback does not fire when the
// snapshot fits: normal reads must keep their exact previous shape.
func TestL1SmallSnapshotIsUnchanged(t *testing.T) {
	snap := Snapshot{
		Root: "/tmp/root", Lane: "lane", ID: 1, Generation: 2, UpdatedAt: "2026-01-01 00:00:00",
	}
	snap.Checkpoint.Goal = "small task"
	snap.Checkpoint.Status = "active"
	snap.Checkpoint.Summary = "did a step"
	snap.Checkpoint.Next = []string{"do the next step"}
	snap.Checkpoint.Blockers = []string{"none right now"}

	body, err := EncodeSnapshot(snap, "l1")
	if err != nil {
		t.Fatalf("l1 encode: %v", err)
	}
	text := string(body)
	if !strings.Contains(text, "do the next step") {
		t.Fatalf("a fitting L1 lost its next step: %s", text)
	}
	if !strings.Contains(text, "none right now") {
		t.Fatalf("a fitting L1 lost its blockers: %s", text)
	}
	if strings.Contains(text, "detail_hint") {
		t.Fatalf("fallback fired for a snapshot that fits the budget: %s", text)
	}
}
