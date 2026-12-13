package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"recalldock.local/recalldock/internal/filelock"
)

func runLockDoctorForTest(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	withArgs(t, append([]string{"recalldock", "doctor", "locks"}, args...)...)
	oldExit := exitFunc
	defer func() { exitFunc = oldExit }()
	code := 0
	exitFunc = func(status int) { code = status }
	stdout, stderr := captureOutput(t, main)
	return stdout, stderr, code
}

func TestDoctorLocksReportsHeldAndIdleFiles(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(tmp, "project")
	vault := filepath.Join(tmp, "vault")
	registry := filepath.Join(tmp, "custom-gateway.json")
	t.Setenv("RECALLDOCK_GATEWAY_REGISTRY", registry)
	dataDir := filepath.Join(tmp, "no-store")
	t.Setenv("RECALLDOCK_DATA_DIR", dataDir)

	idle := []string{
		registry + ".lock",
		filepath.Join(root, ".recalldock", ".binding.lock"),
		filepath.Join(vault, "recalldock", ".export.lock"),
	}
	held := filepath.Join(root, ".recalldock", "work", "lane-a", ".checkpoint.lock")
	for _, path := range append(idle, held) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := filelock.TryAcquire(held)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	args := []string{"--root", root, "--vault", vault}
	stdout, stderr, code := runLockDoctorForTest(t, args...)
	if code != 1 || !strings.Contains(stdout, fmt.Sprintf("[held] %q", held)) {
		t.Fatalf("held lock report: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	for _, path := range idle {
		if !strings.Contains(stdout, fmt.Sprintf("[idle] %q", path)) {
			t.Fatalf("missing idle result for %q: %q", path, stdout)
		}
	}
	if !strings.Contains(stdout, "legacy O_EXCL") || !strings.Contains(stdout, "process list") ||
		!strings.Contains(stdout, "docs/ADVISORY-LOCKS.md") {
		t.Fatalf("missing migration guidance: %q", stdout)
	}

	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code = runLockDoctorForTest(t, args...)
	if code != 0 || stderr != "" || !strings.Contains(stdout, fmt.Sprintf("[idle] %q", held)) {
		t.Fatalf("released lock report: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if _, err := os.Stat(dataDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("doctor should leave the data directory absent: %v", err)
	}
}

func TestDoctorLocksUsesCurrentDirectoryAndLeavesMissingPathsAbsent(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(root, "gateway.json")
	stdout, stderr, code := runLockDoctorForTest(t, "--registry", registry)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "No lock files found") {
		t.Fatalf("empty report: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("doctor changed the directory: %v, %v", entries, err)
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(canonical, ".recalldock", ".binding.lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code = runLockDoctorForTest(t, "--registry", registry)
	if code != 0 || stderr != "" || !strings.Contains(stdout, fmt.Sprintf("[idle] %q", path)) {
		t.Fatalf("current directory report: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestDoctorLocksReportsUnverifiablePath(t *testing.T) {
	root := t.TempDir()
	registry := filepath.Join(root, "gateway.json")
	if err := os.Mkdir(registry+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := runLockDoctorForTest(t, "--registry", registry, "--root", root)
	if code != 1 || !strings.Contains(stdout, fmt.Sprintf("[unverified] %q", registry+".lock")) {
		t.Fatalf("unverifiable lock report: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

// BUG-14: running `doctor locks` without `--root` from a subdirectory of a
// bound project must walk upward to find the enclosing `.recalldock` lock files
// (while still honoring explicit `--root` as exact and never crossing `$HOME`
// or an enclosing git repository boundary).
func TestBug14_DoctorLocksResolvesParentProjectRootFromSubdir(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(tmp, "home")
	proj := filepath.Join(home, "proj")
	sub := filepath.Join(proj, "a", "b")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	registry := filepath.Join(tmp, "gateway.json")
	bindingLock := filepath.Join(proj, ".recalldock", ".binding.lock")
	checkpointLock := filepath.Join(proj, ".recalldock", "work", "lane-1", ".checkpoint.lock")
	for _, path := range []string{bindingLock, checkpointLock} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Chdir(sub)

	// Idle locks in parent project root must be discovered when `--root` is omitted.
	stdout, stderr, code := runLockDoctorForTest(t, "--registry", registry)
	if code != 0 || stderr != "" {
		t.Fatalf("subdir idle report failed: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	for _, path := range []string{bindingLock, checkpointLock} {
		if !strings.Contains(stdout, fmt.Sprintf("[idle] %q", path)) {
			t.Fatalf("expected parent lock %q in stdout: %q", path, stdout)
		}
	}

	// Held lock in parent project root must be reported as held with exit code 1.
	lock, err := filelock.TryAcquire(bindingLock)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	stdout, stderr, code = runLockDoctorForTest(t, "--registry", registry)
	if code != 1 || !strings.Contains(stdout, fmt.Sprintf("[held] %q", bindingLock)) {
		t.Fatalf("subdir held report: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}

	// Explicit `--root` stays exact and does not silently wander upward.
	stdout, stderr, code = runLockDoctorForTest(t, "--registry", registry, "--root", sub)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "No lock files found") {
		t.Fatalf("explicit --root on subdir should stay exact: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// Never treat `$HOME/.recalldock` as a project binding root when walking up.
	homeLock := filepath.Join(home, ".recalldock", ".binding.lock")
	if err := os.MkdirAll(filepath.Dir(homeLock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeLock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unboundSub := filepath.Join(home, "unbound", "deep")
	if err := os.MkdirAll(unboundSub, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(unboundSub)
	stdout, stderr, code = runLockDoctorForTest(t, "--registry", registry)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "No lock files found") {
		t.Fatalf("walking up must stop before $HOME/.recalldock: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// Unbound nested git repo under a bound outer project must not cross its git boundary.
	nestedRepo := filepath.Join(proj, "nested-repo")
	nestedSub := filepath.Join(nestedRepo, "pkg")
	if err := os.MkdirAll(nestedSub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(nestedRepo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(nestedSub)
	stdout, stderr, code = runLockDoctorForTest(t, "--registry", registry)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "No lock files found") {
		t.Fatalf("walking up must stop at enclosing .git boundary: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}
