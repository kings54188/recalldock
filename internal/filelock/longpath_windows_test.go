package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLockSupportsLongWindowsPaths(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("a", 150), strings.Repeat("b", 150))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "test.lock")
	acquire(t, path)
	if _, err := TryAcquire(path); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("long path contention: %v", err)
	}
}
