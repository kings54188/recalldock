package workcapture

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/worklog"
)

func TestGoalTighteningAndLatestIntentPreservation(t *testing.T) {
	projDir := t.TempDir()
	agRoot := t.TempDir()

	hugeInitialPrompt := "Initial multi-paragraph goal: " + strings.Repeat("background specification detail; ", 40)
	latestPrompt := "Switch focus now: fix the race condition in internal/workcapture/observer.go"

	createAntigravityFixture(t, agRoot, "cid-goal-tight", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":` + strconvQuote(hugeInitialPrompt) + `}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Acknowledged initial goal."}`,
		`{"step_index":3,"type":"USER_INPUT","content":` + strconvQuote(latestPrompt) + `}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","content":"Investigating observer.go mutex locks."}`,
	})

	card, err := Capture(context.Background(), CaptureOptions{
		CWD:            projDir,
		Host:           HostAntigravity,
		AntigravityDir: agRoot,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Extract ## Goal section body.
	goalIdx := strings.Index(card.Rendered, "## Goal\n")
	checkIdx := strings.Index(card.Rendered, "\n\n## Checklist")
	if goalIdx < 0 || checkIdx <= goalIdx {
		t.Fatalf("missing Goal/Checklist sections:\n%s", card.Rendered)
	}
	goalSection := card.Rendered[goalIdx+len("## Goal\n") : checkIdx]
	if utf8.RuneCountInString(goalSection) > 540 {
		t.Fatalf("expected tightened ## Goal section (<=540 runes incl. latest intent), got %d:\n%s", utf8.RuneCountInString(goalSection), goalSection)
	}
	if !strings.Contains(goalSection, "Latest intent: Switch focus now: fix the race condition") {
		t.Fatalf("expected newer distinct intent preserved in ## Goal:\n%s", goalSection)
	}
}

func TestChangesSectionProtectsModifiedFilesBeforeOldErrors(t *testing.T) {
	projDir := t.TempDir()
	agRoot := t.TempDir()

	lines := []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Refactor observer and parser"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Editing files and running builds","tool_calls":[` +
			`{"name":"edit_file","args":{"Path":"internal/old_one.go"}},` +
			`{"name":"edit_file","args":{"Path":"internal/middle_two.go"}},` +
			`{"name":"write_file","args":{"Path":"internal/newest_three.go"}},` +
			`{"name":"run_command","args":{"CommandLine":"go test ./old"}},` +
			`{"name":"run_command","args":{"CommandLine":"go test ./new"}}]}`,
		`{"step_index":3,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nSTALE_EARLY_ERROR_MARKER ` + strings.Repeat("noise ", 60) + `"}`,
		`{"step_index":4,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nLATEST_UNRESOLVED_ERROR_MARKER at internal/newest_three.go:88"}`,
	}
	createAntigravityFixture(t, agRoot, "cid-changes-prio", projDir, lines)

	card, err := Capture(context.Background(), CaptureOptions{
		CWD:            projDir,
		Host:           HostAntigravity,
		MaxChars:       950,
		AntigravityDir: agRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	if card.CharCount > 950 {
		t.Fatalf("exceeded tight budget: %d > 950", card.CharCount)
	}
	// Newest modified file must appear BEFORE older files and must NEVER be pushed out.
	idxNewest := strings.Index(card.Rendered, "internal/newest_three.go")
	if idxNewest < 0 {
		t.Fatalf("newest modified file pushed out under tight budget:\n%s", card.Rendered)
	}
	if idxOld := strings.Index(card.Rendered, "internal/old_one.go"); idxOld >= 0 && idxNewest > idxOld {
		t.Fatalf("expected newest modified file listed before older file:\n%s", card.Rendered)
	}
	if !strings.Contains(card.Rendered, "LATEST_UNRESOLVED_ERROR_MARKER") {
		t.Fatalf("expected newest unresolved error preserved:\n%s", card.Rendered)
	}
}

func TestZeroDirectoryPollutionNoCreateRootMarker(t *testing.T) {
	projDir := t.TempDir()
	dataDir := t.TempDir()
	agRoot := t.TempDir()

	createAntigravityFixture(t, agRoot, "cid-nopol", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Verify zero directory pollution persistence"}`,
	})

	s, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	_, saved, err := CaptureAndSave(context.Background(), s, CaptureOptions{
		CWD:                projDir,
		Host:               HostAntigravity,
		Lane:               "auto-net",
		AntigravityDir:     agRoot,
		NoCreateRootMarker: true,
		TriggerReason:      "heartbeat",
	})
	if err != nil {
		t.Fatalf("CaptureAndSave(NoCreateRootMarker=true) failed: %v", err)
	}
	if saved.TriggerReason != "heartbeat" {
		t.Fatalf("expected trigger_reason=heartbeat, got %q", saved.TriggerReason)
	}

	// CRITICAL RED LINE #4: <projDir>/.recalldock MUST NOT exist!
	if _, statErr := os.Stat(filepath.Join(projDir, ".recalldock")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("NoCreateRootMarker polluted working directory with .recalldock: %v", statErr)
	}

	// Verify Read and ReadDeterministicSnapshot still discover it seamlessly!
	snap, err := s.Read(projDir, "auto-net", 0)
	if err != nil {
		t.Fatalf("Read failed to find zero-pollution deterministic_snapshot: %v", err)
	}
	if snap.Kind != opsstore.KindDeterministicSnapshot || snap.DeterministicSnapshot == nil {
		t.Fatalf("unexpected snap: %+v", snap)
	}
	if !strings.Contains(snap.DeterministicSnapshot.Card, "Verify zero directory pollution persistence") {
		t.Fatalf("unexpected card content:\n%s", snap.DeterministicSnapshot.Card)
	}
}

func TestAnomalyScorerHealthyVsTroubledTrajectories(t *testing.T) {
	scorer := NewAnomalyScorer()

	healthy := &ParsedSession{
		Telemetry: SessionTelemetry{
			TotalSteps:          10,
			TotalUserTurns:      2,
			TotalCommands:       3,
			TotalCommandErrors:  0,
			ConsecutiveFailures: 0,
			TotalEdits:          2,
			RecentEditCounts:    map[string]int{"a.go": 1, "b.go": 1},
		},
	}
	hAssess := scorer.Score(ExtractTrajectoryFeatures(healthy))
	if hAssess.Score >= 0.35 {
		t.Fatalf("expected healthy trajectory score < 0.35, got %.3f (%+v)", hAssess.Score, hAssess)
	}

	troubled := &ParsedSession{
		RecentErrors: []string{"err1", "err2", "err3", "err4"},
		Checklist:    []ChecklistItem{{Title: "Fix build", Status: "failed"}},
		Telemetry: SessionTelemetry{
			TotalSteps:          24,
			TotalUserTurns:      1,
			TotalCommands:       5,
			TotalCommandErrors:  4,
			ConsecutiveFailures: 3,
			TotalEdits:          5,
			RecentEditCounts:    map[string]int{"broken.go": 5},
			FailingCmdCounts:    map[string]int{"go test ./...": 3},
			RecentErrorEvents:   4,
		},
	}
	tAssess := scorer.Score(ExtractTrajectoryFeatures(troubled))
	if tAssess.Score < DefaultAnomalyThreshold {
		t.Fatalf("expected troubled trajectory score >= %.2f, got %.3f (%+v)", DefaultAnomalyThreshold, tAssess.Score, tAssess)
	}
}

func TestObserverIdleZeroParseAnomalyTriggerCooldownAndExitFlush(t *testing.T) {
	projDir := t.TempDir()
	dataDir := t.TempDir()
	agRoot := t.TempDir()

	s, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	// Create a formal checkpoint in a separate registered repo? Wait: test BOTH
	// zero-pollution on projDir (no formal marker) AND formal protection via a second test below.
	baseLines := []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Start sidecar observer test"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Reading codebase"}`,
	}
	logPath := createAntigravityFixture(t, agRoot, "cid-obs-1", projDir, baseLines)

	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(logPath, now.Add(-time.Second), now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	obs := NewObserver(s, ObserverConfig{
		CWD:               projDir,
		Host:              HostAntigravity,
		AntigravityDir:    agRoot,
		PollInterval:      10 * time.Second,
		Cooldown:          45 * time.Second,
		HeartbeatInterval: 3 * time.Minute,
		HeartbeatMinSteps: 4,
		HeartbeatMinBytes: 256,
		AnomalyThreshold:  DefaultAnomalyThreshold,
		ExitFlushTimeout:  120 * time.Millisecond,
		Now:               func() time.Time { return now },
	})

	// 1. Initial bind + unchanged PollOnce -> zero parsing (idle path).
	obs.bindInitial(context.Background())
	obs.PollOnce(context.Background())
	st := obs.Stats()
	if st.StatNoChange != 1 || st.ParseRuns != 0 || st.SavesAttempted != 0 {
		t.Fatalf("expected zero-parse idle poll, got %+v", st)
	}

	// 2. Append an error burst (3 consecutive failing commands + repeated same-file churn).
	appendLines := func(extra []string) {
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range extra {
			_, _ = f.WriteString(l + "\n")
		}
		f.Close()
		// Bump mtime explicitly so filesystem timestamp granularity never masks the write.
		bump := time.Now().Add(time.Second)
		_ = os.Chtimes(logPath, bump, bump)
	}
	appendLines([]string{
		`{"step_index":3,"type":"PLANNER_RESPONSE","content":"Retrying fix","tool_calls":[{"name":"edit_file","args":{"Path":"app.go"}},{"name":"edit_file","args":{"Path":"app.go"}},{"name":"edit_file","args":{"Path":"app.go"}},{"name":"edit_file","args":{"Path":"app.go"}},{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
		`{"step_index":4,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nFAIL_BURST_1"}`,
		`{"step_index":5,"type":"PLANNER_RESPONSE","content":"Retrying again","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
		`{"step_index":6,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nFAIL_BURST_2"}`,
		`{"step_index":7,"type":"PLANNER_RESPONSE","content":"Retrying third time","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
		`{"step_index":8,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nFAIL_BURST_3"}`,
	})

	obs.PollOnce(context.Background())
	st = obs.Stats()
	if st.AnomalyTriggers != 1 || st.SavesSucceeded != 1 || st.LastTrigger != "anomaly" {
		t.Fatalf("expected anomaly trigger save, got %+v", st)
	}
	if st.LastAnomalyScore < DefaultAnomalyThreshold {
		t.Fatalf("expected anomaly score >= %.2f, got %.3f", DefaultAnomalyThreshold, st.LastAnomalyScore)
	}

	// Verify ZERO directory pollution!
	if _, statErr := os.Stat(filepath.Join(projDir, ".recalldock")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("observer created .recalldock marker in working dir: %v", statErr)
	}

	// 3. Another change within cooldown (10s < 45s) must be debounced!
	now = now.Add(10 * time.Second)
	appendLines([]string{
		`{"step_index":9,"type":"PLANNER_RESPONSE","content":"Another retry","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
		`{"step_index":10,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nFAIL_BURST_4"}`,
	})
	obs.PollOnce(context.Background())
	if obs.Stats().SavesAttempted != 1 {
		t.Fatalf("cooldown failed to debounce rapid save: %+v", obs.Stats())
	}

	// 4. Advance past HeartbeatInterval (4m), simulate recovery (passing command + steady progress) -> heartbeat trigger!
	now = now.Add(4 * time.Minute)
	appendLines([]string{
		`{"step_index":11,"type":"PLANNER_RESPONSE","content":"Fixed the issue and tests pass","tool_calls":[{"name":"edit_file","args":{"Path":"fix.go"}},{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
		`{"step_index":12,"type":"GENERIC","content":"Command exited with code 0.\n\nCommand output:\nPASS"}`,
		`{"step_index":13,"type":"USER_INPUT","content":"Great, now polish docs and verify"}`,
		`{"step_index":14,"type":"PLANNER_RESPONSE","content":"Polishing docs now with substantial new progress."}`,
	})
	obs.PollOnce(context.Background())
	st = obs.Stats()
	if st.SavesSucceeded != 2 {
		t.Fatalf("expected second save after cooldown/heartbeat, got %+v", st)
	}

	// 5. Append final unsaved turn and trigger StopAndFlush -> exit_rescue must save within <= 150ms!
	appendLines([]string{
		`{"step_index":15,"type":"USER_INPUT","content":"FINAL_EXIT_RESCUE_TURN"}`,
		`{"step_index":16,"type":"PLANNER_RESPONSE","content":"Final state before EOF shutdown."}`,
	})
	finalStats := obs.StopAndFlush()
	if finalStats.ExitFlushSaved != 1 || finalStats.LastTrigger != "exit_rescue" {
		t.Fatalf("expected exit_rescue flush save, got %+v", finalStats)
	}
	if finalStats.LastExitFlushMs > 160 {
		t.Fatalf("exit flush took too long: %dms", finalStats.LastExitFlushMs)
	}

	// Verify single-slot in-place overwrite (still 1 row total!) and latest content saved.
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "operations.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var rowCount int
	if err := db.QueryRow("SELECT count(*) FROM deterministic_snapshots").Scan(&rowCount); err != nil {
		t.Fatal(err)
	}
	if rowCount != 1 {
		t.Fatalf("expected single-slot overwrite (1 row), got %d", rowCount)
	}
	ds, err := s.ReadDeterministicSnapshot(context.Background(), projDir, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ds.Card, "FINAL_EXIT_RESCUE_TURN") || ds.TriggerReason != "exit_rescue" {
		t.Fatalf("exit_rescue snapshot missing latest turn: trigger=%q\n%s", ds.TriggerReason, ds.Card)
	}
}

func TestObserverFailOpenAndFormalCheckpointProtection(t *testing.T) {
	projDir := t.TempDir()
	dataDir := t.TempDir()
	dshRoot := t.TempDir()

	s, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	// Seed a formal checkpoint first.
	formalCP := opsstore.Checkpoint{
		Checkpoint: worklog.Checkpoint{Goal: "Formal protected goal", Summary: "Formal protected summary"},
		Status:     "active",
	}
	if _, err := s.Save(projDir, "formal-lane", 0, formalCP); err != nil {
		t.Fatal(err)
	}

	// Write a corrupt .zstd file to verify fail-open (no panic, no crash).
	corruptDir := filepath.Join(dshRoot, encodeDSHProjectDir(projDir), "session-corrupt")
	if err := os.MkdirAll(corruptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "session.v4.jsonl.zstd"), []byte("not-valid-zstd-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	obs := NewObserver(s, ObserverConfig{
		CWD:            projDir,
		Host:           HostDSH,
		DSHSessionsDir: dshRoot,
	})
	obs.PollOnce(context.Background())
	obs.StopAndFlush()

	// Formal checkpoint must remain 100% untouched.
	snap, err := s.Read(projDir, "formal-lane", 0)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Generation != 1 || snap.Checkpoint.Goal != formalCP.Goal {
		t.Fatalf("formal checkpoint altered: %+v", snap)
	}

	// Also verify fail-open when store is already closed.
	s.Close()
	obs2 := NewObserver(s, ObserverConfig{CWD: projDir, Host: HostAuto})
	obs2.PollOnce(context.Background())
	obs2.StopAndFlush()
}
