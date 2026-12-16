package guard_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/guard"
	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/worklog"
)

func TestWorkCompletionExcludesIntentAcrossProcesses(t *testing.T) {
	const lane = "durable-work"
	if phase := os.Getenv("RD_ORDER_TEST_PHASE"); phase != "" {
		data, root := os.Getenv("RD_ORDER_TEST_DATA"), os.Getenv("RD_ORDER_TEST_ROOT")
		ops, err := opsstore.Open(data, false)
		if err != nil {
			t.Fatal(err)
		}
		defer ops.Close()
		var ctx = context.Background()
		if phase == "locked" {
			timed, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			ctx = timed
		}
		_, err = guard.NewGatewaySessionGuard(data).BeforeGatewayToolCall(ctx, ops, "dsh", "", "test", "fixture", "write", root, lane, nil)
		switch phase {
		case "locked":
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("a verified completion still holds the lane, got %v", err)
			}
		case "completed":
			if err == nil || !strings.Contains(err.Error(), "active or blocked") {
				t.Fatalf("completed lane admitted a new intent, got %v", err)
			}
		}
		os.Exit(0)
	}
	t.Setenv("RECALLDOCK_GUARDS", "on")
	t.Setenv("RECALLDOCK_GUARDS_CONTINUITY", "strict")
	t.Setenv("RECALLDOCK_GUARDS_VERIFIER", "on")
	data, root := t.TempDir(), t.TempDir()
	ops, err := opsstore.Open(data, true)
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	cp := opsstore.Checkpoint{Checkpoint: worklog.Checkpoint{Goal: "Reconcile an isolated operation"}, Status: "active"}
	created, err := ops.Save(root, lane, 0, cp)
	if err != nil {
		t.Fatal(err)
	}
	run := func(ctx context.Context, phase string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkCompletionExcludesIntentAcrossProcesses$")
		cmd.Env = append(os.Environ(), "RD_ORDER_TEST_PHASE="+phase, "RD_ORDER_TEST_DATA="+data, "RD_ORDER_TEST_ROOT="+root)
		if body, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("intent subprocess %s: %v\n%s", phase, err, body)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cp.Status = "completed"
	completed, err := guard.CommitWork(ctx, data, "dsh", "", root, lane, cp.Status, func(ctx context.Context) (opsstore.Snapshot, error) {
		// This is the window between the WAL read and the real SQLite CAS.
		run(ctx, "locked")
		return ops.SaveContext(ctx, root, lane, created.Generation, cp)
	})
	if err != nil || completed.Checkpoint.Status != "completed" {
		t.Fatalf("completion failed: %v", err)
	}
	run(ctx, "completed")
}
