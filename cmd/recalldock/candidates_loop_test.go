package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/store"
)

func TestCandidatesPendingExportsSummaryAndListReportsExpiredCounts(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("loop-sess", "loop-proj", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := s.CommitMemoryCandidates(store.CommitMemoryCandidatesParams{
		SessionID: "loop-sess", Project: "loop-proj",
		Policy: store.CandidateAdmissionPolicy{Now: now.Add(-72 * time.Hour), TTL: time.Hour},
		Candidates: []store.MemoryCandidateInput{{
			Category: store.CandidateCategoryDecision, Statement: "Expired historical decision", Confidence: 0.9,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExpireMemoryCandidates(now.Add(-48 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitMemoryCandidates(store.CommitMemoryCandidatesParams{
		SessionID: "loop-sess", Project: "loop-proj",
		Policy: store.CandidateAdmissionPolicy{Now: now.Add(-6 * time.Hour), TTL: time.Hour},
		Candidates: []store.MemoryCandidateInput{{
			Category: store.CandidateCategoryDecision, Statement: "Overdue architecture decision needing human review", Confidence: 0.95,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitMemoryCandidates(store.CommitMemoryCandidatesParams{
		SessionID: "loop-sess", Project: "loop-proj",
		Policy: store.CandidateAdmissionPolicy{Now: now, TTL: 72 * time.Hour},
		Candidates: []store.MemoryCandidateInput{{
			Category: store.CandidateCategoryProcedure, Statement: "Pending procedure for release verification", Confidence: 0.8,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// candidates list reports overdue & expired counts on stderr while keeping stdout JSON valid.
	withArgs(t, "recalldock", "candidates", "list", "--all", "--json")
	listOut, listErr := captureOutput(t, func() { cmdCandidates(cfg) })
	if !json.Valid([]byte(listOut)) {
		t.Fatalf("candidates list stdout not valid JSON: %q", listOut)
	}
	if !strings.Contains(listErr, "overdue: 1") || !strings.Contains(listErr, "expired: 1") {
		t.Fatalf("candidates list stderr omitted overdue/expired counts: %q", listErr)
	}

	// candidates pending text mode exports title, preview, expiry, OVERDUE marker and expired count.
	withArgs(t, "recalldock", "candidates", "pending", "--all")
	textOut, textErr := captureOutput(t, func() { cmdCandidates(cfg) })
	if textErr != "" {
		t.Fatalf("unexpected stderr: %q", textErr)
	}
	for _, want := range []string{"Pending candidates: 2", "overdue: 1", "expired: 1", "[decision]", "Overdue architecture decision", "expires_at:", "[OVERDUE]", "preview:"} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("pending summary missing %q in:\n%s", want, textOut)
		}
	}

	// candidates pending --category decision --json filters cleanly and returns structured summary.
	withArgs(t, "recalldock", "candidates", "pending", "--project", "loop-proj", "--category", "decision", "--json")
	jsonOut, jsonErr := captureOutput(t, func() { cmdCandidates(cfg) })
	if jsonErr != "" {
		t.Fatalf("unexpected stderr: %q", jsonErr)
	}
	var summary store.PendingCandidateSummary
	if err := json.Unmarshal([]byte(jsonOut), &summary); err != nil {
		t.Fatalf("invalid pending JSON: %v\n%s", err, jsonOut)
	}
	if summary.PendingTotal != 1 || summary.OverdueTotal != 1 || summary.ExpiredTotal != 1 || len(summary.Items) != 1 {
		t.Fatalf("unexpected JSON summary: %+v", summary)
	}
	if summary.Items[0].Category != store.CandidateCategoryDecision || !summary.Items[0].Overdue || summary.Items[0].Title == "" || summary.Items[0].Preview == "" || summary.Items[0].ExpiresAt == "" {
		t.Fatalf("incomplete pending item: %+v", summary.Items[0])
	}
}

func TestCandidatesPendingRejectsInvalidFlagsBeforeStore(t *testing.T) {
	cases := [][]string{
		{"candidates", "pending"},
		{"candidates", "pending", "--all", "--project", "p1"},
		{"candidates", "pending", "--all", "--category", "bogus"},
		{"candidates", "pending", "--all", "--status", "review"},
		{"candidates", "list", "--all", "--category", "decision"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			stubExitWithPanic(t)
			cfg := testConfig(t)
			cfg.DataDir = filepath.Join(cfg.DataDir, "absent")
			withArgs(t, append([]string{"recalldock"}, args...)...)
			_, stderr, recovered := captureOutputAndRecover(t, func() { cmdCandidates(cfg) })
			if recovered == nil || stderr == "" {
				t.Fatalf("invalid args accepted: recovered=%v stderr=%q", recovered, stderr)
			}
			if _, err := os.Stat(cfg.DataDir); !os.IsNotExist(err) {
				t.Fatalf("invalid args created data dir: %v", err)
			}
		})
	}
}
