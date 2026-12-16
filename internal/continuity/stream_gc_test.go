package continuity

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestSweepRetainsLockedStreamAndStableLockAcrossProcesses(t *testing.T) {
	if data := os.Getenv("RD_GC_TEST_DATA"); data != "" {
		got, err := SweepStaleStreams(data, time.Nanosecond, 1, false)
		if err != nil || got != 0 {
			t.Fatalf("GC tried to remove a live stream: %d %v", got, err)
		}
		os.Exit(0)
	}
	data := t.TempDir()
	s, err := NewFramedWALStore(data, 64)
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{Root: t.TempDir(), Lane: "active", ExplicitEnrolled: true}
	rec := Record{OpID: "observed-edit", AttemptID: "1", Kind: KindSideEffect, State: StateVerified}
	if _, err := s.RecordEvent(scope, rec, true); err != nil {
		t.Fatal(err)
	}
	key := streamKey(scope.Root, scope.Lane)
	lockPath := filepath.Join(s.baseDir, "locks", key[:3]+".lock")
	original, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = s.WithLane(ctx, scope.Root, scope.Lane, func(l *LockedLane) error {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSweepRetainsLockedStreamAndStableLockAcrossProcesses$")
		cmd.Env = append(os.Environ(), "RD_GC_TEST_DATA="+data)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sweep subprocess: %v\n%s", err, out)
		}
		rec.OpID, rec.State = "next-edit", StatePrepared
		_, err := l.RecordEvent(scope, rec, true)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := SweepStaleStreams(data, time.Nanosecond, 1, false); err != nil || n != 0 {
		t.Fatalf("prepared record was not retained: %d %v", n, err)
	}
	rec.State = StateVerified
	if _, err := s.RecordEvent(scope, rec, true); err != nil {
		t.Fatal(err)
	}
	if n, err := SweepStaleStreams(data, time.Nanosecond, 1, false); err != nil || n != 1 {
		t.Fatalf("resolved stream was not collected: %d %v", n, err)
	}
	current, err := os.Stat(lockPath)
	if err != nil || !os.SameFile(original, current) {
		t.Fatalf("GC changed the lock identity: %v", err)
	}
}
