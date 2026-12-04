package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/workcapture"
	"recalldock.local/recalldock/internal/worklog"
)

func TestWorkReadStartupBeforeNewSessionLogReturnsLatestHistoricalANotOlderA0(t *testing.T) {
	ctx := context.Background()
	projDir := t.TempDir()
	dataDir := t.TempDir()
	agRoot := t.TempDir()
	regPath := filepath.Join(t.TempDir(), "gateway.json")

	ops, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ops.Close() })

	// Seed an older formal checkpoint first, then use timestamps strictly after
	// wall-clock creation time so both default-lane and formal-lane work_read
	// surface the newer deterministic_snapshot A (not A-0, not B).
	if _, err := ops.Save(projDir, "main-task", 0, opsstore.Checkpoint{
		Checkpoint: worklog.Checkpoint{Goal: "Older formal goal", Summary: "Older formal summary"},
		Status:     "completed",
	}); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()
	tA0 := base.Add(2 * time.Minute)
	tA := base.Add(5 * time.Minute)
	tStartB := base.Add(6 * time.Minute)

	// 1. Seed older historical snapshot A-0 in operations.db.
	if _, err := ops.SaveDeterministicSnapshotWithOptions(ctx, projDir, opsstore.DeterministicSnapshot{
		Host:          workcapture.HostAntigravity,
		HostSessionID: "cid-session-a0",
		Card:          "STALE_OLDER_A0_MARKER_1100",
		TriggerReason: "heartbeat",
		CapturedAt:    tA0.Format(time.RFC3339Nano),
	}, opsstore.DeterministicSaveOptions{NoCreateRootMarker: true}); err != nil {
		t.Fatal(err)
	}

	// 2. Seed latest historical session A on disk (ModTime < startedAt) AND in operations.db.
	seedAGSessionForGatewayTest(t, agRoot, "cid-session-a", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Previous session A with FRESH_RESCUE_A_MARKER_9981"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Completed work in session A for FRESH_RESCUE_A_MARKER_9981."}`,
	}, tA)
	if _, _, err := workcapture.CaptureAndSave(ctx, ops, workcapture.CaptureOptions{
		CWD:                projDir,
		Host:               workcapture.HostAntigravity,
		AntigravityDir:     agRoot,
		NoCreateRootMarker: true,
		TriggerReason:      "exit_rescue",
		Now:                func() time.Time { return tA },
	}); err != nil {
		t.Fatal(err)
	}

	// 3. New Session B starts BEFORE Session B's transcript exists on disk.
	//    Observer startup polls/binds while only historical Session A exists.
	nowB := tStartB
	obsB := workcapture.NewObserver(ops, workcapture.ObserverConfig{
		CWD:               projDir,
		Host:              workcapture.HostAntigravity,
		AntigravityDir:    agRoot,
		PollInterval:      10 * time.Second,
		Cooldown:          45 * time.Second,
		HeartbeatInterval: 4 * time.Minute,
		HeartbeatMinSteps: 2,
		HeartbeatMinBytes: 64,
		Now:               func() time.Time { return nowB },
	})
	obsB.PollOnce(ctx)

	if got := obsB.CurrentSlotKey(); got != "" {
		t.Fatalf("expected CurrentSlotKey() == \"\" before Session B log exists, got %q", got)
	}

	pool := NewPool(regPath, ops)
	pool.Host = workcapture.HostAntigravity
	pool.CurrentSnapshotSlotKey = obsB.CurrentSlotKey
	t.Cleanup(func() { pool.Close() })

	c, err := client.NewInProcessClient(NewServer(pool))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Initialize(ctx, mcp.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}

	assertReadsSessionA := func(stage string) {
		t.Helper()
		for _, lane := range []string{"default", "main-task"} {
			resL1 := schemaCall(t, ctx, c, "work_read", map[string]any{
				"root": projDir,
				"lane": lane,
				"mode": "l1",
			})
			if resL1.IsError {
				t.Fatalf("[%s] lane=%s L1 error: %s", stage, lane, schemaText(t, resL1))
			}
			l1 := schemaText(t, resL1)
			if !strings.Contains(l1, "cid-session-a") {
				t.Fatalf("[%s] lane=%s L1 expected cid-session-a, got:\n%s", stage, lane, l1)
			}
			if strings.Contains(l1, "cid-session-a0") || strings.Contains(l1, "cid-session-b") {
				t.Fatalf("[%s] lane=%s L1 returned wrong snapshot (regressed to A-0 or self-shadowed B):\n%s", stage, lane, l1)
			}

			resL2 := schemaCall(t, ctx, c, "work_read", map[string]any{
				"root": projDir,
				"lane": lane,
				"mode": "l2",
			})
			if resL2.IsError {
				t.Fatalf("[%s] lane=%s L2 error: %s", stage, lane, schemaText(t, resL2))
			}
			l2 := schemaText(t, resL2)
			if !strings.Contains(l2, "FRESH_RESCUE_A_MARKER_9981") {
				t.Fatalf("[%s] lane=%s L2 missing Session A marker:\n%s", stage, lane, l2)
			}
			if strings.Contains(l2, "STALE_OLDER_A0_MARKER_1100") || strings.Contains(l2, "SESSION_B_OWN_MARKER_4420") {
				t.Fatalf("[%s] lane=%s L2 leaked A-0 or self-shadowed B:\n%s", stage, lane, l2)
			}
		}
	}

	// Phase 1: Session B log does not exist yet -> work_read MUST return A (NOT A-0).
	assertReadsSessionA("startup_before_b_log")

	// Phase 2: Session B log is created (ModTime > startedAt), observer switches immediately on 1 tick,
	// and Session B persists its own heartbeat snapshot.
	nowB = nowB.Add(10 * time.Second)
	logB := seedAGSessionForGatewayTest(t, agRoot, "cid-session-b", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Session B begins with SESSION_B_OWN_MARKER_4420"}`,
	}, nowB)
	obsB.PollOnce(ctx)
	if got := obsB.CurrentSlotKey(); got != "session:antigravity:cid-session-b" {
		t.Fatalf("expected CurrentSlotKey to switch to session B on single poll, got %q", got)
	}

	// Advance past HeartbeatInterval and grow Session B so it writes its own snapshot.
	nowB = nowB.Add(5 * time.Minute)
	f, err := os.OpenFile(logB, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Session B progress SESSION_B_OWN_MARKER_4420"}` + "\n")
	_, _ = f.WriteString(`{"step_index":3,"type":"USER_INPUT","content":"Continue work in Session B SESSION_B_OWN_MARKER_4420"}` + "\n")
	f.Close()
	if err := os.Chtimes(logB, nowB, nowB); err != nil {
		t.Fatal(err)
	}
	obsB.PollOnce(ctx)
	if obsB.Stats().SavesSucceeded != 1 {
		t.Fatalf("expected Session B to persist its own heartbeat snapshot, got %+v", obsB.Stats())
	}

	// work_read MUST STILL return A (neither self-shadowed by B nor regressed to A-0).
	assertReadsSessionA("after_b_live_and_saved")
}
