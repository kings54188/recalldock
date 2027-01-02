package opsstore

import (
	"testing"
	"time"

	"recalldock.local/recalldock/internal/worklog"
)

func TestSessionVerifiedOperationsScopingAndDedupe(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	s, err := Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Historical session writes an already-verified operation on lane-a.
	if err := s.RegisterHostSession("codex-prev", "codex", root); err != nil {
		t.Fatal(err)
	}
	prevStore := s.WithWriter(Writer{Host: "codex", HostSessionID: "codex-prev"})
	if _, err := prevStore.Save(root, "lane-a", 0, Checkpoint{
		Checkpoint: worklog.Checkpoint{
			Goal:    "Prior session work",
			Summary: "Completed prior check",
			Next:    []string{"hand off"},
			Operations: []worklog.Operation{
				{ID: "prev-op", InputFingerprint: "sha-prev", Status: "verified", Evidence: "go test ./old PASS"},
			},
		},
		Status: "active",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.EndHostSession("codex-prev", "codex", root); err != nil {
		t.Fatal(err)
	}

	time.Sleep(2 * time.Millisecond)

	// Start current session and a concurrent sibling session.
	if err := s.RegisterHostSession("codex-curr", "codex", root); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterHostSession("codex-other", "codex", root); err != nil {
		t.Fatal(err)
	}

	// No checkpoints yet in current session -> empty.
	got, err := s.SessionVerifiedOperations("codex-curr", "codex", root)
	if err != nil || len(got) != 0 {
		t.Fatalf("expected no verified ops before session work, got=%+v err=%v", got, err)
	}

	// Concurrent sibling writes a verified op -> must NOT leak into codex-curr.
	otherStore := s.WithWriter(Writer{Host: "codex", HostSessionID: "codex-other"})
	if _, err := otherStore.Save(root, "lane-other", 0, Checkpoint{
		Checkpoint: worklog.Checkpoint{
			Goal:    "Sibling task",
			Summary: "Sibling verified",
			Next:    []string{"done"},
			Operations: []worklog.Operation{
				{ID: "sibling-op", InputFingerprint: "sha-sib", Status: "verified", Evidence: "sibling PASS"},
			},
		},
		Status: "active",
	}); err != nil {
		t.Fatal(err)
	}

	// Unattributed gateway writer from a DIFFERENT host -> must NOT leak into codex-curr.
	claudeGateway := s.WithWriter(Writer{Host: "claude-code", GatewaySessionID: "gateway-other-host"})
	if _, err := claudeGateway.Save(root, "lane-claude", 0, Checkpoint{
		Checkpoint: worklog.Checkpoint{
			Goal:    "Other host task",
			Summary: "Other host verified",
			Next:    []string{"done"},
			Operations: []worklog.Operation{
				{ID: "claude-op", InputFingerprint: "sha-claude", Status: "verified", Evidence: "claude PASS"},
			},
		},
		Status: "active",
	}); err != nil {
		t.Fatal(err)
	}

	// Current session appends a non-verified event on lane-a (carrying over prev-op unchanged)
	// and then verifies a new op via unattributed same-host gateway writer (real plugin shape).
	codexGateway := s.WithWriter(Writer{Host: "codex", GatewaySessionID: "gateway-codex-1"})
	if _, err := codexGateway.Append(root, "lane-a", 1, Event{
		ID: "new-op", InputFingerprint: "sha-new", Kind: "validation", Status: "started", Summary: "Starting test",
	}, Patch{}); err != nil {
		t.Fatal(err)
	}
	if _, err := codexGateway.Append(root, "lane-a", 2, Event{
		ID: "new-op", InputFingerprint: "sha-new", Kind: "validation", Status: "verified", Summary: "Store tests passed", Evidence: "go test ./internal/store => ok",
	}, Patch{}); err != nil {
		t.Fatal(err)
	}

	// Explicit session writer saves a verified op and a retracted op (verified -> failed) on lane-b.
	currStore := s.WithWriter(Writer{Host: "codex", HostSessionID: "codex-curr"})
	if _, err := currStore.Save(root, "lane-b", 0, Checkpoint{
		Checkpoint: worklog.Checkpoint{
			Goal:    "Build memory loop",
			Summary: "Implemented loop",
			Next:    []string{"verify"},
			Operations: []worklog.Operation{
				{ID: "kept-op", InputFingerprint: "sha-kept", Status: "verified", Evidence: "go vet ./... exit 0"},
				{ID: "retracted-op", InputFingerprint: "sha-ret", Status: "verified", Evidence: "initial pass"},
			},
		},
		Status: "active",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := currStore.Append(root, "lane-b", 1, Event{
		ID: "retracted-op", InputFingerprint: "sha-ret", Kind: "validation", Status: "failed", Summary: "Regressed on retry",
	}, Patch{}); err != nil {
		t.Fatal(err)
	}

	got, err = s.SessionVerifiedOperations("codex-curr", "codex", root)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("expected exactly 2 verified ops (new-op, kept-op), got %d: %+v", len(got), got)
	}
	if got[0].Lane != "lane-a" || got[0].OpID != "new-op" || got[0].Summary != "Store tests passed" {
		t.Fatalf("unexpected first verified op: %+v", got[0])
	}
	if got[1].Lane != "lane-b" || got[1].OpID != "kept-op" || got[1].Evidence != "go vet ./... exit 0" {
		t.Fatalf("unexpected second verified op: %+v", got[1])
	}

	// After ending host session, repeated queries return empty (idempotent SessionEnd).
	if err := s.EndHostSession("codex-curr", "codex", root); err != nil {
		t.Fatal(err)
	}
	afterEnd, err := s.SessionVerifiedOperations("codex-curr", "codex", root)
	if err != nil || len(afterEnd) != 0 {
		t.Fatalf("expected empty after session ended, got=%+v err=%v", afterEnd, err)
	}
}
