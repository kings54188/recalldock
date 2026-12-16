package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/store"
)

func TestMemoryImportanceScoreUsesFrequencyFreshnessAndPin(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	created := now.Add(-90 * 24 * time.Hour).Format("2006-01-02 15:04:05")
	old := store.Observation{ID: 1, CreatedAt: created}
	fresh := store.Observation{ID: 2, CreatedAt: now.Format("2006-01-02 15:04:05"), RecallCount: 10}
	oldScore := memoryImportanceScore(old, now)
	freshScore := memoryImportanceScore(fresh, now)
	if freshScore.Score <= oldScore.Score {
		t.Fatalf("fresh/recalled score %.2f should exceed old score %.2f", freshScore.Score, oldScore.Score)
	}
	if got := memoryImportanceScore(store.Observation{ID: 3, CreatedAt: created, Pinned: true}, now).Score; got < 90 {
		t.Fatalf("pinned score = %.2f, want >=90", got)
	}
	if freshScore.Score < 0 || freshScore.Score > 100 {
		t.Fatalf("score out of bounds: %.2f", freshScore.Score)
	}
}

func TestBriefDateEndIsInclusiveDay(t *testing.T) {
	got, err := parseBriefDate("2026-12-15", true)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("end bound = %s, want %s", got, want)
	}
	if _, err := parseBriefDate("yesterday-ish", false); err == nil {
		t.Fatal("invalid date accepted")
	}
}

func TestCmdBriefIsProjectAndTimeScopedMarkdown(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("brief-session-a", "brief-a", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("brief-session-b", "brief-b", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct{ session, project, title, content string }{
		{"brief-session-a", "brief-a", "Current decision", "Use bounded local summaries for review."},
		{"brief-session-b", "brief-b", "Other project secret", "This must not appear in the brief."},
	} {
		if _, err := s.AddObservation(store.AddObservationParams{SessionID: entry.session, Type: "decision", Title: entry.title, Content: entry.content, Project: entry.project}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	withArgs(t, "recalldock", "brief", "--project", "brief-a", "--since", "2026-01-01")
	out, stderr := captureOutput(t, func() { cmdBrief(cfg) })
	if stderr != "" {
		t.Fatalf("stderr = %q", stderr)
	}
	if !strings.Contains(out, "# RecallDock 项目简报：brief-a") || !strings.Contains(out, "Current decision") {
		t.Fatalf("missing brief content: %s", out)
	}
	if strings.Contains(out, "Other project secret") {
		t.Fatalf("cross-project content leaked: %s", out)
	}
}

func TestCmdBriefOutputIsPrivate(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("brief-private-session", "brief-private-project", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddObservation(store.AddObservationParams{SessionID: "brief-private-session", Type: "decision", Title: "Synthetic private fixture", Content: "Synthetic private content", Project: "brief-private-project"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "brief.md")
	withArgs(t, "recalldock", "brief", "--project", "brief-private-project", "--output", output)
	_, stderr := captureOutput(t, func() { cmdBrief(cfg) })
	if stderr != "" {
		t.Fatalf("stderr = %q", stderr)
	}
	info, err := os.Stat(output)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); runtime.GOOS != "windows" && got != 0600 {
		t.Fatalf("brief mode = %04o, want 0600", got)
	}
}
