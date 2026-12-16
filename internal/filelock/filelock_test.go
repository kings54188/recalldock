package filelock

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func acquire(t *testing.T, path string) *Lock {
	t.Helper()
	lock, err := TryAcquire(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	})
	return lock
}

func TestLockReleaseLeavesPathAndIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.lock")
	lock := acquire(t, path)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TryAcquire(path); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("second acquisition while held: %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("lock path was removed or replaced: %v", err)
	}
	acquire(t, path)
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := TryAcquire(path); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("releasing the old lock disturbed its successor: %v", err)
	}
}

func TestExistingLockProbeDoesNotCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.lock")
	if _, err := TryAcquireExisting(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("probing a missing lock: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the probe created a lock path: %v", err)
	}
	lock := acquire(t, path)
	if _, err := TryAcquireExisting(path); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("probing a held lock: %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	probe, err := TryAcquireExisting(path)
	if err != nil {
		t.Fatalf("probing an idle lock: %v", err)
	}
	if err := probe.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestOfflineUpgradeAcceptsLegacyLockFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.lock")
	legacy, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	// The legacy writer is stopped, leaving its create-only marker behind.
	lock := acquire(t, path)
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyWriterRefusesReleasedAdvisoryLockFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.lock")
	if err := acquire(t, path).Release(); err != nil {
		t.Fatal(err)
	}
	// Rolling back requires offline cleanup before an old writer can start.
	legacy, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		legacy.Close()
	}
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("legacy writer accepted the retained file: %v", err)
	}
}

func TestLockNeedsAnExistingParent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "test.lock")
	if _, err := TryAcquire(path); !errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing parent: %v", err)
	}
}

func TestLockRejectsDirectory(t *testing.T) {
	if lock, err := TryAcquire(t.TempDir()); err == nil || errors.Is(err, ErrUnavailable) {
		if lock != nil {
			lock.Release()
		}
		t.Fatalf("directory: %v", err)
	}
}

func TestLockRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "test.lock")
	if err := os.Symlink(target, path); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink privilege unavailable: %v", err)
		}
		t.Fatal(err)
	}
	if lock, err := TryAcquire(path); err == nil || errors.Is(err, ErrUnavailable) {
		if lock != nil {
			lock.Release()
		}
		t.Fatalf("symlink: %v", err)
	}
	body, err := os.ReadFile(target)
	if err != nil || string(body) != "keep" {
		t.Fatalf("lock target changed: %q, %v", body, err)
	}
	acquire(t, target)
}

func TestConcurrentAcquisitionsNeverOverlap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.lock")
	start := make(chan struct{})
	var workers sync.WaitGroup
	var inside, acquired atomic.Int32
	for range 16 {
		workers.Go(func() {
			<-start
			for range 32 {
				lock, err := TryAcquire(path)
				if errors.Is(err, ErrUnavailable) {
					runtime.Gosched()
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				if inside.Add(1) != 1 {
					t.Error("two holders in the critical section")
				}
				acquired.Add(1)
				runtime.Gosched()
				inside.Add(-1)
				if err := lock.Release(); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	close(start)
	workers.Wait()
	if acquired.Load() < 2 {
		t.Fatalf("too few successful acquisitions: %d", acquired.Load())
	}
}

func TestLockReleasedWhenProcessDies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crash.lock")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLockHelperProcess$")
	cmd.Env = append(os.Environ(), "RECALLDOCK_TEST_FILELOCK_HELPER="+path)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "locked" {
		t.Fatalf("child did not acquire lock: %q, %v", line, err)
	}
	if _, err := TryAcquire(path); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("child lock was not exclusive: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) {
		t.Fatalf("child did not exit following kill: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected the dead process's lock file to remain: %v", err)
	}
	acquire(t, path)
}

func TestLockHelperProcess(t *testing.T) {
	path := os.Getenv("RECALLDOCK_TEST_FILELOCK_HELPER")
	if path == "" {
		return
	}
	acquire(t, path)
	fmt.Println("locked")
	// Keep the writer alive until its parent kills it.
	_, _ = os.Stdin.Read(make([]byte, 1))
}
