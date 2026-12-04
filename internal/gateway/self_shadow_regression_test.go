package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	_ "modernc.org/sqlite"

	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/workcapture"
	"recalldock.local/recalldock/internal/worklog"
)

func seedAGSessionForGatewayTest(t *testing.T, agRoot, cid, projDir string, lines []string, modTime time.Time) string {
	t.Helper()
	dbPath := filepath.Join(agRoot, "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		title TEXT NOT NULL DEFAULT '',
		workspace_uris TEXT NOT NULL,
		step_count INTEGER NOT NULL DEFAULT 0,
		last_modified_time TEXT NOT NULL,
		parent_conversation_id TEXT NOT NULL DEFAULT '',
		killed INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		t.Fatal(err)
	}
	slashed := filepath.ToSlash(filepath.Clean(projDir))
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	uris, _ := json.Marshal([]string{"file://" + slashed})
	_, err = db.Exec(`INSERT OR REPLACE INTO conversation_summaries(conversation_id, title, workspace_uris, step_count, last_modified_time, parent_conversation_id, killed) VALUES(?,?,?,?,?,?,0)`,
		cid, "Test "+cid, string(uris), len(lines), modTime.UTC().Format(time.RFC3339Nano), "")
	if err != nil {
		t.Fatal(err)
	}
	logDir := filepath.Join(agRoot, "brain", cid, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "transcript.jsonl")
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(logPath, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	return logPath
}

func TestWorkReadNoSelfShadowingEndToEndL1AndL2(t *testing.T) {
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

	t0 := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

	// 1. Session A runs and persists a rescue snapshot containing a unique handoff secret phrase.
	seedAGSessionForGatewayTest(t, agRoot, "cid-session-a", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Continue database migration with handoff SECRET_HANDOFF_ALPHA_7749"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Prepared migration plan for SECRET_HANDOFF_ALPHA_7749."}`,
	}, t0)

	_, savedA, err := workcapture.CaptureAndSave(ctx, ops, workcapture.CaptureOptions{
		CWD:                projDir,
		Host:               workcapture.HostAntigravity,
		AntigravityDir:     agRoot,
		NoCreateRootMarker: true,
		TriggerReason:      "exit_rescue",
		Now:                func() time.Time { return t0 },
	})
	if err != nil {
		t.Fatalf("Session A CaptureAndSave failed: %v", err)
	}
	if savedA.SlotKey != "session:antigravity:cid-session-a" {
		t.Fatalf("unexpected Session A slot key: %q", savedA.SlotKey)
	}

	// 2. Session B starts in the same workspace, binds its observer, and writes its OWN newer snapshot.
	t1 := t0.Add(10 * time.Minute)
	logB := seedAGSessionForGatewayTest(t, agRoot, "cid-session-b", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"New session B starting with SESSION_B_SELF_MARKER_9912"}`,
	}, t1.Add(time.Second))

	nowB := t1
	obsB := workcapture.NewObserver(ops, workcapture.ObserverConfig{
		CWD:               projDir,
		Host:              workcapture.HostAntigravity,
		AntigravityDir:    agRoot,
		Cooldown:          45 * time.Second,
		HeartbeatInterval: 4 * time.Minute,
		HeartbeatMinSteps: 2,
		HeartbeatMinBytes: 64,
		Now:               func() time.Time { return nowB },
	})
	// Poll once to discover and bind Session B.
	obsB.PollOnce(ctx)
	if got := obsB.CurrentSlotKey(); got != "session:antigravity:cid-session-b" {
		t.Fatalf("expected observer B to bind session B, got %q", got)
	}

	// Append Session B progress and advance past HeartbeatInterval so Session B writes its own snapshot.
	nowB = nowB.Add(5 * time.Minute)
	f, err := os.OpenFile(logB, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Session B working on SESSION_B_SELF_MARKER_9912"}` + "\n")
	_, _ = f.WriteString(`{"step_index":3,"type":"USER_INPUT","content":"Check previous context for SESSION_B_SELF_MARKER_9912"}` + "\n")
	f.Close()
	_ = os.Chtimes(logB, time.Now().Add(2*time.Second), time.Now().Add(2*time.Second))

	obsB.PollOnce(ctx)
	if obsB.Stats().SavesSucceeded != 1 {
		t.Fatalf("expected Session B to persist its own heartbeat snapshot, got %+v", obsB.Stats())
	}

	// 3. Wire observer B's CurrentSlotKey callback into gateway Pool & MCP Server.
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

	// Verify L1 work_read returns Session A (NOT Session B).
	resL1 := schemaCall(t, ctx, c, "work_read", map[string]any{
		"root": projDir,
		"lane": "default",
		"mode": "l1",
	})
	if resL1.IsError {
		t.Fatalf("work_read L1 returned error: %s", schemaText(t, resL1))
	}
	l1Body := schemaText(t, resL1)
	if !strings.Contains(l1Body, "cid-session-a") {
		t.Fatalf("work_read L1 did not return Session A:\n%s", l1Body)
	}
	if strings.Contains(l1Body, "cid-session-b") || strings.Contains(l1Body, "SESSION_B_SELF_MARKER_9912") {
		t.Fatalf("work_read L1 was self-shadowed by Session B:\n%s", l1Body)
	}

	// Verify L2 work_read returns Session A's full card with handoff secret phrase (NOT Session B).
	resL2 := schemaCall(t, ctx, c, "work_read", map[string]any{
		"root": projDir,
		"lane": "default",
		"mode": "l2",
	})
	if resL2.IsError {
		t.Fatalf("work_read L2 returned error: %s", schemaText(t, resL2))
	}
	l2Body := schemaText(t, resL2)
	if !strings.Contains(l2Body, "SECRET_HANDOFF_ALPHA_7749") {
		t.Fatalf("work_read L2 missing Session A handoff marker:\n%s", l2Body)
	}
	if strings.Contains(l2Body, "SESSION_B_SELF_MARKER_9912") {
		t.Fatalf("work_read L2 was self-shadowed by Session B:\n%s", l2Body)
	}

	// 4. Separate workspace with a formal checkpoint + ONLY Session B's newer heartbeat:
	// work_read must NOT attach Session B's own heartbeat or report stale_formal_checkpoint.
	formalDir := t.TempDir()
	if _, err := ops.Save(formalDir, "main", 0, opsstore.Checkpoint{
		Checkpoint: worklog.Checkpoint{Goal: "Formal goal unaffected by self heartbeat", Summary: "Current formal summary"},
		Status:     "active",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.SaveDeterministicSnapshotWithOptions(ctx, formalDir, opsstore.DeterministicSnapshot{
		Host:          workcapture.HostAntigravity,
		HostSessionID: "cid-session-b",
		Card:          "SESSION_B_OWN_HEARTBEAT_CARD",
		TriggerReason: "heartbeat",
		CapturedAt:    time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339Nano),
	}, opsstore.DeterministicSaveOptions{NoCreateRootMarker: true}); err != nil {
		t.Fatal(err)
	}
	resFormal := schemaCall(t, ctx, c, "work_read", map[string]any{
		"root": formalDir,
		"lane": "main",
		"mode": "l1",
	})
	if resFormal.IsError {
		t.Fatalf("work_read on formal checkpoint failed: %s", schemaText(t, resFormal))
	}
	formalBody := schemaText(t, resFormal)
	if strings.Contains(formalBody, "stale_formal_checkpoint") || strings.Contains(formalBody, "deterministic_snapshot") {
		t.Fatalf("own session heartbeat falsely triggered stale_formal_checkpoint:\n%s", formalBody)
	}
}

func TestWorkReadHistorySurfacesDeterministicSnapshotsViaMCP(t *testing.T) {
	ctx := context.Background()
	projDir := t.TempDir()
	dataDir := t.TempDir()
	regPath := filepath.Join(t.TempDir(), "gateway.json")

	ops, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ops.Close() })

	// Seed one formal checkpoint + two deterministic snapshots from different sessions.
	if _, err := ops.Save(projDir, "task-main", 0, opsstore.Checkpoint{
		Checkpoint: worklog.Checkpoint{Goal: "Formal checkpoint goal", Summary: "Formal summary"},
		Status:     "active",
	}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 4, 16, 0, 0, 0, time.UTC)
	for i, tc := range []struct {
		id      string
		host    string
		trigger string
		score   float64
	}{
		{"sess-old", "antigravity", "exit_rescue", 0.12},
		{"sess-new", "dsh", "anomaly", 0.87},
	} {
		_, err := ops.SaveDeterministicSnapshotWithOptions(ctx, projDir, opsstore.DeterministicSnapshot{
			Host:          tc.host,
			HostSessionID: tc.id,
			Card:          "snapshot card for " + tc.id,
			CharCount:     250 + i*10,
			AnomalyScore:  tc.score,
			TriggerReason: tc.trigger,
			CapturedAt:    base.Add(time.Duration(i+1) * time.Minute).Format(time.RFC3339Nano),
		}, opsstore.DeterministicSaveOptions{NoCreateRootMarker: true})
		if err != nil {
			t.Fatal(err)
		}
	}

	pool := NewPool(regPath, ops)
	t.Cleanup(func() { pool.Close() })
	c, err := client.NewInProcessClient(NewServer(pool))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Initialize(ctx, mcp.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}

	res := schemaCall(t, ctx, c, "work_read", map[string]any{
		"root": projDir,
		"lane": "task-main",
		"view": "history",
	})
	if res.IsError {
		t.Fatalf("work_read(view=history) returned error: %s", schemaText(t, res))
	}

	var env struct {
		Mode string `json:"mode"`
		Data struct {
			Tasks                  []opsstore.Task                         `json:"tasks"`
			DeterministicSnapshots []opsstore.DeterministicSnapshotSummary `json:"deterministic_snapshots"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(schemaText(t, res)), &env); err != nil {
		t.Fatalf("invalid history JSON: %v\n%s", err, schemaText(t, res))
	}
	if len(env.Data.Tasks) != 1 || env.Data.Tasks[0].Goal != "Formal checkpoint goal" {
		t.Fatalf("formal history damaged: %+v", env.Data.Tasks)
	}
	if len(env.Data.DeterministicSnapshots) != 2 {
		t.Fatalf("expected 2 deterministic snapshot summaries, got %+v", env.Data.DeterministicSnapshots)
	}
	first := env.Data.DeterministicSnapshots[0]
	if first.SlotKey != "session:dsh:sess-new" || first.Host != "dsh" || first.TriggerReason != "anomaly" || first.AnomalyScore != 0.87 || first.CharCount != 260 || first.CapturedAt == "" {
		t.Fatalf("unexpected first snapshot metadata: %+v", first)
	}
	second := env.Data.DeterministicSnapshots[1]
	if second.SlotKey != "session:antigravity:sess-old" || second.Host != "antigravity" || second.TriggerReason != "exit_rescue" {
		t.Fatalf("unexpected second snapshot metadata: %+v", second)
	}
}
