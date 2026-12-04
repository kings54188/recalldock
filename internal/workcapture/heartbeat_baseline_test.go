package workcapture

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/opsstore"
)

func appendAntigravityLines(t *testing.T, logPath string, lines []string, modTime time.Time) {
	t.Helper()
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		if _, err := f.WriteString(l + "\n"); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(logPath, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

func TestObserverHeartbeatBaselineAnchoredOnBindAndSessionSwitch(t *testing.T) {
	projDir := t.TempDir()
	dataDir := t.TempDir()
	agRoot := t.TempDir()

	s, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	logPathA := createAntigravityFixture(t, agRoot, "cid-hb-a", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Start healthy session A"}`,
	})

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	// Mark session A as strictly newer than observer startup so it binds as live
	// deterministically regardless of wall-clock time.
	if err := os.Chtimes(logPathA, now.Add(time.Second), now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	obs := NewObserver(s, ObserverConfig{
		CWD:               projDir,
		Host:              HostAntigravity,
		AntigravityDir:    agRoot,
		PollInterval:      10 * time.Second,
		Cooldown:          45 * time.Second,
		HeartbeatInterval: 4 * time.Minute,
		HeartbeatMinSteps: 4,
		HeartbeatMinBytes: 256,
		AnomalyThreshold:  DefaultAnomalyThreshold,
		ExitFlushTimeout:  120 * time.Millisecond,
		Now:               func() time.Time { return now },
	})

	// Before bind, CurrentSlotKey must be empty.
	if got := obs.CurrentSlotKey(); got != "" {
		t.Fatalf("expected empty CurrentSlotKey before bind, got %q", got)
	}

	// Bind session A at t=0.
	obs.bindInitial(context.Background())
	if got := obs.CurrentSlotKey(); got != "session:antigravity:cid-hb-a" {
		t.Fatalf("unexpected CurrentSlotKey after bind: got %q", got)
	}

	// Concurrent reads of CurrentSlotKey must remain race-free during polling.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = obs.CurrentSlotKey()
		}
	}()

	// At t=30s (< 4m HeartbeatInterval), append substantial healthy progress (>4 steps and >256 bytes).
	now = now.Add(30 * time.Second)
	appendAntigravityLines(t, logPathA, []string{
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Investigating code path 1 with substantial details."}`,
		`{"step_index":3,"type":"USER_INPUT","content":"Continue refactoring step 2."}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","content":"Updated files cleanly without any errors."}`,
		`{"step_index":5,"type":"USER_INPUT","content":"Proceed to step 3 verification."}`,
		`{"step_index":6,"type":"PLANNER_RESPONSE","content":"All checks looking healthy so far."}`,
	}, now.Add(time.Second))

	obs.PollOnce(context.Background())
	wg.Wait()

	st := obs.Stats()
	if st.HeartbeatTriggers != 0 || st.SavesAttempted != 0 {
		t.Fatalf("new session fired early heartbeat before HeartbeatInterval elapsed: %+v", st)
	}

	// Advance clock across HeartbeatInterval (t=4m05s >= 4m) -> deferred delta triggers heartbeat!
	now = now.Add(3*time.Minute + 35*time.Second)
	obs.PollOnce(context.Background())
	st = obs.Stats()
	if st.HeartbeatTriggers != 1 || st.SavesSucceeded != 1 || st.LastTrigger != "heartbeat" {
		t.Fatalf("expected heartbeat after crossing HeartbeatInterval, got %+v", st)
	}

	// Simulate switching to a brand-new session B at t=5m: heartbeat anchor must reset to bind time!
	now = now.Add(1 * time.Minute)
	logPathB := createAntigravityFixture(t, agRoot, "cid-hb-b", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Start brand-new session B with big initial payload"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Reading project structure cleanly."}`,
		`{"step_index":3,"type":"USER_INPUT","content":"Analyze module layout."}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","content":"Completed initial analysis with zero failures."}`,
		`{"step_index":5,"type":"USER_INPUT","content":"Summarize findings."}`,
		`{"step_index":6,"type":"PLANNER_RESPONSE","content":"Summary ready for review."}`,
	})
	_ = os.Chtimes(logPathB, now.Add(time.Second), now.Add(time.Second))

	// Force relocate ticks (shouldRelocate triggers every 3 ticks).
	obs.PollOnce(context.Background())
	obs.PollOnce(context.Background())
	obs.PollOnce(context.Background())

	if got := obs.CurrentSlotKey(); got != "session:antigravity:cid-hb-b" {
		t.Fatalf("expected observer to switch CurrentSlotKey to session B, got %q", got)
	}
	st = obs.Stats()
	if st.HeartbeatTriggers != 1 {
		t.Fatalf("switched session B fired premature heartbeat at bind time: %+v", st)
	}

	// Advance past HeartbeatInterval for session B -> heartbeat should now fire for B.
	now = now.Add(4*time.Minute + 5*time.Second)
	obs.PollOnce(context.Background())
	st = obs.Stats()
	if st.HeartbeatTriggers != 2 || st.SavesSucceeded != 2 {
		t.Fatalf("expected heartbeat for switched session B after HeartbeatInterval, got %+v", st)
	}
}

func TestObserverHeartbeatBaselineDoesNotBlockAnomalyOrExitRescue(t *testing.T) {
	// Subcase 1: High anomaly score triggers immediately even before HeartbeatInterval.
	t.Run("anomaly_not_blocked", func(t *testing.T) {
		projDir := t.TempDir()
		dataDir := t.TempDir()
		agRoot := t.TempDir()

		s, err := opsstore.Open(dataDir, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })

		logPath := createAntigravityFixture(t, agRoot, "cid-anom-early", projDir, []string{
			`{"step_index":1,"type":"USER_INPUT","content":"Start session that hits errors immediately"}`,
		})

		now := time.Date(2026, 12, 4, 13, 0, 0, 0, time.UTC)
		obs := NewObserver(s, ObserverConfig{
			CWD:               projDir,
			Host:              HostAntigravity,
			AntigravityDir:    agRoot,
			Cooldown:          45 * time.Second,
			HeartbeatInterval: 10 * time.Minute,
			AnomalyThreshold:  DefaultAnomalyThreshold,
			Now:               func() time.Time { return now },
		})
		obs.bindInitial(context.Background())

		// Only 15 seconds elapsed (< 10m HeartbeatInterval), but 3 consecutive failures + edit churn occur.
		now = now.Add(15 * time.Second)
		appendAntigravityLines(t, logPath, []string{
			`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Trying fix","tool_calls":[{"name":"edit_file","args":{"Path":"bad.go"}},{"name":"edit_file","args":{"Path":"bad.go"}},{"name":"edit_file","args":{"Path":"bad.go"}},{"name":"edit_file","args":{"Path":"bad.go"}},{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
			`{"step_index":3,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nERR_1"}`,
			`{"step_index":4,"type":"PLANNER_RESPONSE","content":"Retry 2","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
			`{"step_index":5,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nERR_2"}`,
			`{"step_index":6,"type":"PLANNER_RESPONSE","content":"Retry 3","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
			`{"step_index":7,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nERR_3"}`,
		}, time.Now().Add(time.Second))

		obs.PollOnce(context.Background())
		st := obs.Stats()
		if st.AnomalyTriggers != 1 || st.SavesSucceeded != 1 || st.LastTrigger != "anomaly" {
			t.Fatalf("expected immediate anomaly trigger despite fresh heartbeat anchor, got %+v", st)
		}
	})

	// Subcase 2: Exit rescue triggers immediately on shutdown even before HeartbeatInterval.
	t.Run("exit_rescue_not_blocked", func(t *testing.T) {
		projDir := t.TempDir()
		dataDir := t.TempDir()
		agRoot := t.TempDir()

		s, err := opsstore.Open(dataDir, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })

		logPath := createAntigravityFixture(t, agRoot, "cid-exit-early", projDir, []string{
			`{"step_index":1,"type":"USER_INPUT","content":"Start short session that exits early"}`,
		})

		now := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)
		obs := NewObserver(s, ObserverConfig{
			CWD:               projDir,
			Host:              HostAntigravity,
			AntigravityDir:    agRoot,
			HeartbeatInterval: 10 * time.Minute,
			ExitFlushTimeout:  120 * time.Millisecond,
			Now:               func() time.Time { return now },
		})
		obs.bindInitial(context.Background())

		// Only 20 seconds elapsed (< 10m HeartbeatInterval), healthy delta written, then exit!
		now = now.Add(20 * time.Second)
		appendAntigravityLines(t, logPath, []string{
			`{"step_index":2,"type":"USER_INPUT","content":"EARLY_EXIT_RESCUE_MARKER_5512"}`,
			`{"step_index":3,"type":"PLANNER_RESPONSE","content":"Captured key decision before exit."}`,
		}, time.Now().Add(time.Second))

		obs.PollOnce(context.Background())
		if obs.Stats().SavesSucceeded != 0 {
			t.Fatalf("healthy early delta should not trigger heartbeat before exit: %+v", obs.Stats())
		}

		finalStats := obs.StopAndFlush()
		if finalStats.ExitFlushSaved != 1 || finalStats.LastTrigger != "exit_rescue" {
			t.Fatalf("expected exit_rescue save on early shutdown, got %+v", finalStats)
		}

		ds, err := s.ReadDeterministicSnapshot(context.Background(), projDir, "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(ds.Card, "EARLY_EXIT_RESCUE_MARKER_5512") {
			t.Fatalf("exit_rescue snapshot missing expected content:\n%s", ds.Card)
		}
	})
}
