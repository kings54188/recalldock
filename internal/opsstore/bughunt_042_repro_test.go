package opsstore

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestB2_02_HelperChild is invoked as a subprocess by
// TestB2_02_ConcurrentFirstInitOperationsDBDoesNotLockTimeout to exercise real
// multi-process SQLite file-lock contention during brand-new operations.db init.
func TestB2_02_HelperChild(t *testing.T) {
	dir := os.Getenv("RECALLDOCK_B202_DIR")
	if dir == "" {
		return
	}
	root := os.Getenv("RECALLDOCK_B202_ROOT")
	worker := os.Getenv("RECALLDOCK_B202_WORKER")
	if readyDir := os.Getenv("RECALLDOCK_B202_READY_DIR"); readyDir != "" {
		readyFile := filepath.Join(readyDir, "worker-"+worker)
		if err := os.WriteFile(readyFile, []byte("ready"), 0o600); err != nil {
			t.Fatalf("write ready marker: %v", err)
		}
	}
	if goFile := os.Getenv("RECALLDOCK_B202_GO_FILE"); goFile != "" {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(goFile); err == nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	s, err := Open(dir, true)
	if err != nil {
		t.Fatalf("Open(%q, true): %v", dir, err)
	}
	defer s.Close()
	_, err = s.SaveDeterministicSnapshotWithOptions(context.Background(), root, DeterministicSnapshot{
		Kind:          "deterministic_snapshot",
		Root:          root,
		Lane:          "race",
		Host:          "none",
		Goal:          "worker-" + worker,
		Summary:       "concurrent multi-process init repro",
		Card:          "card",
		CharCount:     4,
		TriggerReason: "manual",
		CapturedAt:    time.Now().UTC().Format(time.RFC3339Nano),
	}, DeterministicSaveOptions{NoCreateRootMarker: true})
	if err != nil {
		t.Fatalf("SaveDeterministicSnapshot: %v", err)
	}
}

// B2-02 (in-process): Multiple concurrent connections initializing a brand-new
// operations.db simultaneously must not fail with SQLITE_BUSY / database lock
// timeout during initial file creation, PRAGMA journal_mode=WAL switch, and DDL.
func TestB2_02_ConcurrentFirstInitInProcessDoesNotLockTimeout(t *testing.T) {
	const rounds = 4
	const workers = 16

	for round := 0; round < rounds; round++ {
		dir := t.TempDir()
		root := filepath.Join(t.TempDir(), fmt.Sprintf("proj-%d", round))
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		errs := make(chan string, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				s, err := Open(dir, true)
				if err != nil {
					errs <- fmt.Sprintf("round %d worker %d Open failed: %v", round, idx, err)
					return
				}
				defer s.Close()
				_, err = s.SaveDeterministicSnapshotWithOptions(context.Background(), root, DeterministicSnapshot{
					Kind:          "deterministic_snapshot",
					Root:          root,
					Lane:          "race",
					Host:          "none",
					Goal:          fmt.Sprintf("inproc-worker-%d", idx),
					Summary:       "concurrent in-process init repro",
					Card:          "card",
					CharCount:     4,
					TriggerReason: "manual",
					CapturedAt:    time.Now().UTC().Format(time.RFC3339Nano),
				}, DeterministicSaveOptions{NoCreateRootMarker: true})
				if err != nil {
					errs <- fmt.Sprintf("round %d worker %d SaveDeterministicSnapshot failed: %v", round, idx, err)
				}
			}(i)
		}

		close(start)
		wg.Wait()
		close(errs)

		var failures []string
		for msg := range errs {
			failures = append(failures, msg)
		}
		if len(failures) > 0 {
			t.Fatalf("concurrent in-process first-time operations.db init failed (%d/%d in round %d), first failure:\n%s", len(failures), workers, round, failures[0])
		}
	}
}

// B2-02 (multi-process): Multiple processes synchronized at a barrier before
// opening and initializing a brand-new operations.db must not fail with
// SQLITE_BUSY / database lock timeout during initial file creation,
// journal_mode=WAL switch, and schema DDL.
func TestB2_02_ConcurrentFirstInitOperationsDBDoesNotLockTimeout(t *testing.T) {
	const rounds = 4
	const workers = 12

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	for round := 0; round < rounds; round++ {
		dir := t.TempDir()
		root := filepath.Join(t.TempDir(), fmt.Sprintf("proj-%d", round))
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		barrierDir := t.TempDir()
		readyDir := filepath.Join(barrierDir, "ready")
		if err := os.MkdirAll(readyDir, 0o755); err != nil {
			t.Fatal(err)
		}
		goFile := filepath.Join(barrierDir, "go")

		errs := make(chan string, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				cmd := exec.Command(exe, "-test.run=^TestB2_02_HelperChild$")
				cmd.Env = append(os.Environ(),
					"RECALLDOCK_B202_DIR="+dir,
					"RECALLDOCK_B202_ROOT="+root,
					"RECALLDOCK_B202_READY_DIR="+readyDir,
					"RECALLDOCK_B202_GO_FILE="+goFile,
					fmt.Sprintf("RECALLDOCK_B202_WORKER=%d", idx),
				)
				out, err := cmd.CombinedOutput()
				if err != nil {
					errs <- fmt.Sprintf("round %d worker %d failed (%v): %s", round, idx, err, strings.TrimSpace(string(out)))
				}
			}(i)
		}

		// Wait until all child processes have started and reached the barrier,
		// then release them together so Open() collides tightly on WAL/DDL init.
		waitDeadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(waitDeadline) {
			entries, _ := os.ReadDir(readyDir)
			if len(entries) >= workers {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if err := os.WriteFile(goFile, []byte("go"), 0o600); err != nil {
			t.Fatalf("write go barrier: %v", err)
		}

		wg.Wait()
		close(errs)

		var failures []string
		for msg := range errs {
			failures = append(failures, msg)
		}
		if len(failures) > 0 {
			t.Fatalf("concurrent multi-process first-time operations.db init failed (%d/%d in round %d), first failure:\n%s", len(failures), workers, round, failures[0])
		}
	}
}
