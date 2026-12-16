//go:build unix

package continuity_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/continuity"
	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/worklog"
)

// TestHelperSIGKILLChild runs inside a dedicated child process for real SIGKILL
// and sudden quota-cutoff counterfactual recovery tests on Unix platforms.
func TestHelperSIGKILLChild(t *testing.T) {
	mode := os.Getenv("CONT_CHILD_MODE")
	if mode == "" {
		return
	}
	dataDir := os.Getenv("CONT_DATA_DIR")
	workRoot := os.Getenv("CONT_WORK_ROOT")
	lane := os.Getenv("CONT_LANE")

	store, err := continuity.NewFramedWALStore(dataDir, 64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "NewFramedWALStore: %v\n", err)
		os.Exit(2)
	}
	scope := continuity.Scope{
		Host:             "dsh",
		SessionID:        "dsh-child-crash-1",
		Root:             workRoot,
		Lane:             lane,
		ExplicitEnrolled: true,
	}
	targetFile := filepath.Join(workRoot, "artifact.txt")

	switch mode {
	case "sigkill_prepared_before_mutation":
		if _, err := continuity.PrepareSideEffect(store, scope, "op-write-1", "att-1", "write_file", targetFile, 1, true); err != nil {
			fmt.Fprintf(os.Stderr, "PrepareSideEffect: %v\n", err)
			os.Exit(3)
		}
		fmt.Println("READY_FOR_SIGKILL")
		os.Stdout.Sync()
		for {
			time.Sleep(50 * time.Millisecond)
		}

	case "sigkill_dispatched_after_mutation_no_ack":
		if _, err := continuity.PrepareSideEffect(store, scope, "op-write-2", "att-1", "write_file", targetFile, 1, true); err != nil {
			os.Exit(3)
		}
		if _, err := store.RecordEvent(scope, continuity.Record{
			OpID:               "op-write-2",
			AttemptID:          "att-1",
			Kind:               continuity.KindSideEffect,
			OpType:             "write_file",
			State:              continuity.StateDispatched,
			TargetRef:          "artifact.txt",
			SemanticGeneration: 1,
		}, true); err != nil {
			os.Exit(3)
		}
		if err := os.WriteFile(targetFile, []byte("SIDE_EFFECT_APPLIED_V1\n"), 0o600); err != nil {
			os.Exit(4)
		}
		fmt.Println("READY_FOR_SIGKILL")
		os.Stdout.Sync()
		for {
			time.Sleep(50 * time.Millisecond)
		}

	case "quota_cutoff_acknowledged_no_stop":
		if _, err := continuity.PrepareSideEffect(store, scope, "op-migrate-3", "att-1", "run_migration", targetFile, 1, true); err != nil {
			os.Exit(3)
		}
		_ = os.WriteFile(targetFile, []byte("MIGRATED_UNVERIFIED\n"), 0o600)
		postSHA, _ := continuity.FileSHA256(targetFile)
		if _, err := store.RecordEvent(scope, continuity.Record{
			OpID:               "op-migrate-3",
			AttemptID:          "att-1",
			Kind:               continuity.KindSideEffect,
			OpType:             "run_migration",
			State:              continuity.StateAcknowledged,
			TargetRef:          "artifact.txt",
			TargetPostSHA256:   postSHA,
			SemanticGeneration: 1,
		}, true); err != nil {
			os.Exit(3)
		}
		os.Exit(77)

	case "sigkill_during_snapshot_replacement":
		for i := 1; i <= 10; i++ {
			if _, err := store.RecordEvent(scope, continuity.Record{
				OpID:               fmt.Sprintf("op-%d", i),
				AttemptID:          "att-1",
				Kind:               continuity.KindSideEffect,
				OpType:             "step_op",
				State:              continuity.StateVerified,
				EvidenceRef:        fmt.Sprintf("ev-%d", i),
				SemanticGeneration: 1,
			}, true); err != nil {
				os.Exit(3)
			}
		}
		store.OnCrashPoint = func(cp continuity.CrashPoint) {
			if cp == continuity.CrashBeforeSnapshotRename {
				fmt.Println("READY_FOR_SIGKILL")
				os.Stdout.Sync()
				for {
					time.Sleep(50 * time.Millisecond)
				}
			}
		}
		_, _ = store.Compact(scope)
	}
}

func runSIGKILLScenario(t *testing.T, mode, dataDir, workRoot, lane string, expectSignal bool) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperSIGKILLChild$")
	cmd.Env = append(os.Environ(),
		"CONT_CHILD_MODE="+mode,
		"CONT_DATA_DIR="+dataDir,
		"CONT_WORK_ROOT="+workRoot,
		"CONT_LANE="+lane,
	)
	if !expectSignal {
		err := cmd.Run()
		if err == nil {
			t.Fatalf("expected non-zero abrupt exit for %s", mode)
		}
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	rd := bufio.NewReader(stdout)
	line, err := rd.ReadString('\n')
	if err != nil || !strings.Contains(line, "READY_FOR_SIGKILL") {
		_ = cmd.Process.Kill()
		t.Fatalf("child %s did not reach crash point: line=%q err=%v", mode, line, err)
	}
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL failed: %v", err)
	}
	_ = cmd.Wait()
}

func TestSIGKILLAndQuotaCutoffCounterfactualRecovery(t *testing.T) {
	t.Run("prepared_before_side_effect_sigkill", func(t *testing.T) {
		dataDir := t.TempDir()
		workRoot := t.TempDir()
		ops, err := opsstore.Open(dataDir, true)
		if err != nil {
			t.Fatal(err)
		}
		defer ops.Close()
		_, err = ops.Save(workRoot, "lane-a1", 0, opsstore.Checkpoint{
			Checkpoint: worklog.Checkpoint{
				Goal:    "Produce verified artifact.txt once",
				Summary: "Initialized task",
				Next:    []string{"Write artifact.txt and verify"},
			},
			Status: "active",
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(workRoot, "artifact.txt"), []byte("INITIAL\n"), 0o600)

		runSIGKILLScenario(t, "sigkill_prepared_before_mutation", dataDir, workRoot, "lane-a1", true)

		store, _ := continuity.NewFramedWALStore(dataDir, 64)
		brief, raw, err := continuity.Reconcile(context.Background(), store, ops, workRoot, "lane-a1")
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > continuity.ResumeBriefBudgetBytes {
			t.Fatalf("resume brief exceeded 2 KiB budget: %d", len(raw))
		}
		if brief.UnconfirmedCount != 1 || len(brief.Operations) != 1 {
			t.Fatalf("expected 1 unconfirmed op, got %+v", brief)
		}
		op := brief.Operations[0]
		if op.EffectiveState != continuity.StateUnknown || op.Resolution != continuity.ResolutionTargetUnchanged {
			t.Fatalf("expected UNKNOWN + UNKNOWN_TARGET_UNCHANGED, got %+v", op)
		}
	})

	t.Run("dispatched_after_mutation_before_ack_sigkill", func(t *testing.T) {
		dataDir := t.TempDir()
		workRoot := t.TempDir()
		ops, _ := opsstore.Open(dataDir, true)
		defer ops.Close()
		_, _ = ops.Save(workRoot, "lane-a2", 0, opsstore.Checkpoint{
			Checkpoint: worklog.Checkpoint{Goal: "Apply single non-idempotent mutation"},
			Status:     "active",
		})
		_ = os.WriteFile(filepath.Join(workRoot, "artifact.txt"), []byte("INITIAL\n"), 0o600)

		runSIGKILLScenario(t, "sigkill_dispatched_after_mutation_no_ack", dataDir, workRoot, "lane-a2", true)

		store, _ := continuity.NewFramedWALStore(dataDir, 64)
		brief, _, err := continuity.Reconcile(context.Background(), store, ops, workRoot, "lane-a2")
		if err != nil {
			t.Fatal(err)
		}
		if brief.UnconfirmedCount != 1 {
			t.Fatalf("expected 1 unconfirmed op, got %+v", brief)
		}
		op := brief.Operations[0]
		if op.EffectiveState != continuity.StateUnknown || op.Resolution != continuity.ResolutionTargetModified {
			t.Fatalf("expected UNKNOWN + UNKNOWN_TARGET_MODIFIED, got %+v", op)
		}
	})

	t.Run("quota_cutoff_acknowledged_not_verified", func(t *testing.T) {
		dataDir := t.TempDir()
		workRoot := t.TempDir()
		ops, _ := opsstore.Open(dataDir, true)
		defer ops.Close()
		_, _ = ops.Save(workRoot, "lane-a3", 0, opsstore.Checkpoint{
			Checkpoint: worklog.Checkpoint{Goal: "Run migration and verify checksum"},
			Status:     "active",
		})

		runSIGKILLScenario(t, "quota_cutoff_acknowledged_no_stop", dataDir, workRoot, "lane-a3", false)

		store, _ := continuity.NewFramedWALStore(dataDir, 64)
		brief, _, err := continuity.Reconcile(context.Background(), store, ops, workRoot, "lane-a3")
		if err != nil {
			t.Fatal(err)
		}
		if brief.SemanticStatus != "active" || brief.SemanticGeneration != 1 {
			t.Fatalf("automatic log must NEVER overwrite semantic status or generation: %+v", brief)
		}
		if brief.PendingVerification != 1 || brief.ReasonCode != "RECOVERED_PENDING_VERIFICATION" {
			t.Fatalf("expected ACKNOWLEDGED to remain pending verification, got %+v", brief)
		}
	})

	t.Run("sigkill_mid_snapshot_replacement", func(t *testing.T) {
		dataDir := t.TempDir()
		workRoot := t.TempDir()
		runSIGKILLScenario(t, "sigkill_during_snapshot_replacement", dataDir, workRoot, "lane-a4", true)

		store, _ := continuity.NewFramedWALStore(dataDir, 64)
		brief, _, err := continuity.Reconcile(context.Background(), store, nil, workRoot, "lane-a4")
		if err != nil {
			t.Fatal(err)
		}
		if brief.MaxSeq != 10 || len(brief.Operations) != 10 {
			t.Fatalf("lost records during snapshot SIGKILL: MaxSeq=%d ops=%d", brief.MaxSeq, len(brief.Operations))
		}
		if !brief.SemanticIntentMissing {
			t.Fatalf("expected honest SemanticIntentMissing=true when no semantic Work exists")
		}
	})
}

func TestReadOnlyParentPermissionFailClosedUnix(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses chmod 0500")
	}
	workRoot := t.TempDir()
	enrScope := continuity.Scope{Host: "dsh", SessionID: "s1", Root: workRoot, Lane: "fault-lane", ExplicitEnrolled: true}
	roBase := filepath.Join(t.TempDir(), "readonly_parent")
	_ = os.MkdirAll(roBase, 0o500)
	defer os.Chmod(roBase, 0o700)

	roStore, _ := continuity.NewFramedWALStore(filepath.Join(roBase, "sub"), 64)
	sideEffectRan := false
	_, err := continuity.PrepareSideEffect(roStore, enrScope, "op-critical", "a1", "delete_resource", filepath.Join(workRoot, "x.txt"), 1, true)
	if err == nil {
		sideEffectRan = true
	}
	if !errors.Is(err, continuity.ErrDurabilityRequired) || sideEffectRan {
		t.Fatalf("expected ErrDurabilityRequired blocking side-effect before execution, got err=%v ran=%v", err, sideEffectRan)
	}
}
