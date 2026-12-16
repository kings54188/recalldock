package workcapture

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/opsstore"
)

func TestObserverDoesNotExcludePreStartupHistoricalSessionAndSwitchesOnLiveSession(t *testing.T) {
	ctx := context.Background()
	projDir := t.TempDir()
	dataDir := t.TempDir()
	agRoot := t.TempDir()

	s, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	tA0 := time.Date(2026, 12, 4, 12, 3, 44, 0, time.UTC)
	tA := time.Date(2026, 12, 4, 12, 14, 38, 0, time.UTC)
	tStart := time.Date(2026, 12, 4, 12, 15, 0, 0, time.UTC)

	// Seed older snapshot A-0 directly in operations.db.
	_, err = s.SaveDeterministicSnapshotWithOptions(ctx, projDir, opsstore.DeterministicSnapshot{
		Host:          HostAntigravity,
		HostSessionID: "cid-hist-a0",
		Card:          "OLDER_SNAPSHOT_A0_MARKER",
		TriggerReason: "heartbeat",
		CapturedAt:    tA0.Format(time.RFC3339Nano),
	}, opsstore.DeterministicSaveOptions{NoCreateRootMarker: true})
	if err != nil {
		t.Fatal(err)
	}

	// Seed finished historical session A on disk (ModTime < startedAt) and persist its rescue snapshot.
	logA := createAntigravityFixture(t, agRoot, "cid-hist-a", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Historical session A work with LATEST_RESCUE_A_MARKER"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Saved rescue state for LATEST_RESCUE_A_MARKER."}`,
	})
	if err := os.Chtimes(logA, tA, tA); err != nil {
		t.Fatal(err)
	}
	_, savedA, err := CaptureAndSave(ctx, s, CaptureOptions{
		CWD:                projDir,
		Host:               HostAntigravity,
		AntigravityDir:     agRoot,
		NoCreateRootMarker: true,
		TriggerReason:      "exit_rescue",
		Now:                func() time.Time { return tA },
	})
	if err != nil {
		t.Fatal(err)
	}
	if savedA.SlotKey != "session:antigravity:cid-hist-a" {
		t.Fatalf("unexpected A slot key: %q", savedA.SlotKey)
	}

	// New Observer starts for session B BEFORE session B's transcript exists on disk.
	now := tStart
	obs := NewObserver(s, ObserverConfig{
		CWD:               projDir,
		Host:              HostAntigravity,
		AntigravityDir:    agRoot,
		PollInterval:      10 * time.Second,
		Cooldown:          45 * time.Second,
		HeartbeatInterval: 4 * time.Minute,
		HeartbeatMinSteps: 2,
		HeartbeatMinBytes: 64,
		Now:               func() time.Time { return now },
	})
	obs.bindInitial(ctx)

	// Pre-startup historical session A MUST NOT be reported as CurrentSlotKey().
	if got := obs.CurrentSlotKey(); got != "" {
		t.Fatalf("expected empty CurrentSlotKey when only pre-startup session A exists, got %q", got)
	}
	// Reading with ExcludeSlotKey=obs.CurrentSlotKey() MUST return A, NOT older A-0.
	ds, err := s.ReadDeterministicSnapshotWithOptions(ctx, projDir, "", opsstore.ReadOptions{
		ExcludeSlotKey: obs.CurrentSlotKey(),
	})
	if err != nil || ds == nil {
		t.Fatalf("ReadDeterministicSnapshotWithOptions failed: err=%v ds=%+v", err, ds)
	}
	if ds.HostSessionID != "cid-hist-a" || !strings.Contains(ds.Card, "LATEST_RESCUE_A_MARKER") {
		t.Fatalf("expected snapshot A, got %q (%s)", ds.HostSessionID, ds.Card)
	}

	// Even if session A's mtime equals startedAt exactly (no backward tolerance), it stays non-live.
	if err := os.Chtimes(logA, tStart, tStart); err != nil {
		t.Fatal(err)
	}
	obsEqual := NewObserver(s, ObserverConfig{
		CWD:            projDir,
		Host:           HostAntigravity,
		AntigravityDir: agRoot,
		Now:            func() time.Time { return tStart },
	})
	obsEqual.bindInitial(ctx)
	if got := obsEqual.CurrentSlotKey(); got != "" {
		t.Fatalf("ModTime == startedAt must NOT be treated as live, got %q", got)
	}
	// Restore logA mtime to tA.
	_ = os.Chtimes(logA, tA, tA)

	// Idle poll while session B has not appeared yet: zero parses, still non-live.
	now = now.Add(5 * time.Second)
	obs.PollOnce(ctx)
	if got := obs.CurrentSlotKey(); got != "" {
		t.Fatalf("expected empty CurrentSlotKey while session B not yet written, got %q", got)
	}

	// Now session B's transcript is created with ModTime > startedAt.
	// Because !boundIsLive, a SINGLE PollOnce tick must immediately rediscover and switch to B!
	now = now.Add(5 * time.Second)
	logB := createAntigravityFixture(t, agRoot, "cid-live-b", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"New session B starting SESSION_B_LIVE_MARKER"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Working in session B."}`,
	})
	if err := os.Chtimes(logB, now, now); err != nil {
		t.Fatal(err)
	}

	obs.PollOnce(ctx)
	if got := obs.CurrentSlotKey(); got != "session:antigravity:cid-live-b" {
		t.Fatalf("expected immediate live switch to session B on single PollOnce, got %q", got)
	}

	// Advance past HeartbeatInterval so session B persists its own snapshot.
	now = now.Add(5 * time.Minute)
	appendAntigravityLines(t, logB, []string{
		`{"step_index":3,"type":"USER_INPUT","content":"More session B progress SESSION_B_LIVE_MARKER"}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","content":"Completed step in session B."}`,
	}, now)
	obs.PollOnce(ctx)
	if obs.Stats().SavesSucceeded != 1 {
		t.Fatalf("expected session B to save its own snapshot, got %+v", obs.Stats())
	}

	// Reading with ExcludeSlotKey=obs.CurrentSlotKey() MUST still return A (never self-shadow B, never regress to A-0).
	dsAfterB, err := s.ReadDeterministicSnapshotWithOptions(ctx, projDir, "", opsstore.ReadOptions{
		ExcludeSlotKey: obs.CurrentSlotKey(),
	})
	if err != nil || dsAfterB == nil {
		t.Fatalf("ReadDeterministicSnapshotWithOptions after B save failed: err=%v ds=%+v", err, dsAfterB)
	}
	if dsAfterB.HostSessionID != "cid-hist-a" || !strings.Contains(dsAfterB.Card, "LATEST_RESCUE_A_MARKER") {
		t.Fatalf("expected snapshot A after B wrote its own snapshot, got %q", dsAfterB.HostSessionID)
	}
}

func TestObserverBecomesLiveOnObservedFileGrowth(t *testing.T) {
	ctx := context.Background()
	projDir := t.TempDir()
	dataDir := t.TempDir()
	agRoot := t.TempDir()

	s, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	t0 := time.Date(2026, 12, 4, 13, 0, 0, 0, time.UTC)
	logPath := createAntigravityFixture(t, agRoot, "cid-same-growth", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Initial line written right before observer start"}`,
	})
	// File created 1s before observer started -> initially non-live.
	if err := os.Chtimes(logPath, t0.Add(-time.Second), t0.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}

	now := t0
	obs := NewObserver(s, ObserverConfig{
		CWD:            projDir,
		Host:           HostAntigravity,
		AntigravityDir: agRoot,
		Now:            func() time.Time { return now },
	})
	obs.bindInitial(ctx)
	if got := obs.CurrentSlotKey(); got != "" {
		t.Fatalf("expected non-live empty CurrentSlotKey before growth, got %q", got)
	}

	// Condition (b): file grows in size even if filesystem mtime stays coarse (unchanged).
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"step_index":2,"type":"PLANNER_RESPONSE","content":"File grew in size"}` + "\n")
	f.Close()
	_ = os.Chtimes(logPath, t0.Add(-time.Second), t0.Add(-time.Second))

	obs.PollOnce(ctx)
	if got := obs.CurrentSlotKey(); got != "session:antigravity:cid-same-growth" {
		t.Fatalf("expected observer to become live after observed size growth, got %q", got)
	}
}

func TestObserverExitFlushRediscoversShortLiveSessionWithoutTouchingOldSession(t *testing.T) {
	ctx := context.Background()

	t.Run("short_live_session_rescued_on_exit", func(t *testing.T) {
		projDir := t.TempDir()
		dataDir := t.TempDir()
		agRoot := t.TempDir()

		s, err := opsstore.Open(dataDir, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })

		tOld := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)
		tStart := tOld.Add(30 * time.Second)

		logOld := createAntigravityFixture(t, agRoot, "cid-old-before-short", projDir, []string{
			`{"step_index":1,"type":"USER_INPUT","content":"Old finished session"}`,
		})
		_ = os.Chtimes(logOld, tOld, tOld)

		now := tStart
		obs := NewObserver(s, ObserverConfig{
			CWD:              projDir,
			Host:             HostAntigravity,
			AntigravityDir:   agRoot,
			ExitFlushTimeout: 120 * time.Millisecond,
			Now:              func() time.Time { return now },
		})
		// Startup sees only old session -> boundIsLive == false.
		obs.bindInitial(ctx)
		if got := obs.CurrentSlotKey(); got != "" {
			t.Fatalf("expected non-live before short session appears, got %q", got)
		}

		// Short session B writes its log and exits BEFORE any PollOnce tick fires!
		now = tStart.Add(3 * time.Second)
		logShort := createAntigravityFixture(t, agRoot, "cid-short-live", projDir, []string{
			`{"step_index":1,"type":"USER_INPUT","content":"SHORT_SESSION_RESCUE_TOKEN_8821"}`,
			`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Captured quick work before exit."}`,
		})
		_ = os.Chtimes(logShort, now, now)

		st := obs.StopAndFlush()
		if st.ExitFlushSaved != 1 || st.LastTrigger != "exit_rescue" {
			t.Fatalf("expected exit_rescue to rediscover and save short live session, got %+v", st)
		}
		if got := obs.CurrentSlotKey(); got != "session:antigravity:cid-short-live" {
			t.Fatalf("expected CurrentSlotKey to become cid-short-live after exit rescue write, got %q", got)
		}

		ds, err := s.ReadDeterministicSnapshot(ctx, projDir, "")
		if err != nil || ds == nil {
			t.Fatalf("failed reading saved exit_rescue snapshot: err=%v ds=%+v", err, ds)
		}
		if ds.HostSessionID != "cid-short-live" || !strings.Contains(ds.Card, "SHORT_SESSION_RESCUE_TOKEN_8821") {
			t.Fatalf("unexpected rescued snapshot: id=%q card=%s", ds.HostSessionID, ds.Card)
		}
	})

	t.Run("no_new_session_exit_does_not_overwrite_historical", func(t *testing.T) {
		projDir := t.TempDir()
		dataDir := t.TempDir()
		agRoot := t.TempDir()

		s, err := opsstore.Open(dataDir, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })

		tOld := time.Date(2026, 12, 4, 14, 10, 0, 0, time.UTC)
		tStart := tOld.Add(30 * time.Second)

		logOld := createAntigravityFixture(t, agRoot, "cid-old-untouched", projDir, []string{
			`{"step_index":1,"type":"USER_INPUT","content":"Old untouched session"}`,
		})
		_ = os.Chtimes(logOld, tOld, tOld)

		// Even without bindInitial (boundPath == ""), exiting when only a pre-startup
		// historical session exists must NOT flush or create a snapshot for it.
		obs := NewObserver(s, ObserverConfig{
			CWD:              projDir,
			Host:             HostAntigravity,
			AntigravityDir:   agRoot,
			ExitFlushTimeout: 120 * time.Millisecond,
			Now:              func() time.Time { return tStart },
		})
		st := obs.StopAndFlush()
		if st.ExitFlushSaved != 0 || st.SavesAttempted != 0 {
			t.Fatalf("exit flush must not save untouched historical session, got %+v", st)
		}
		if got := obs.CurrentSlotKey(); got != "" {
			t.Fatalf("expected empty CurrentSlotKey after idle exit, got %q", got)
		}
	})
}
