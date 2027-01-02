package rabm_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/rabm"
)

func TestSweepPreservesSessionLockFileInode(t *testing.T) {
	dataDir := t.TempDir()
	if err := rabm.UpdateSession(dataDir, "dsh", "sess-keep-lock", func(st *rabm.SessionState) error {
		st.StepIdx = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	key, err := rabm.SessionKey("dsh", "sess-keep-lock")
	if err != nil {
		t.Fatal(err)
	}
	rtDir := filepath.Join(dataDir, "runtime", "rabm")
	lockPath := filepath.Join(rtDir, "session-"+key+".lock")
	statePath := filepath.Join(rtDir, "session-"+key+".json")
	before, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatalf("stat lock before sweep: %v", err)
	}
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(statePath, past, past); err != nil {
		t.Fatal(err)
	}
	removed, err := rabm.SweepExpired(dataDir, 24*time.Hour)
	if err != nil || removed != 1 {
		t.Fatalf("SweepExpired removed=%d err=%v, want 1", removed, err)
	}
	after, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatalf("sweep removed stable lock file: %v", err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("sweep replaced lock file inode")
	}
}
