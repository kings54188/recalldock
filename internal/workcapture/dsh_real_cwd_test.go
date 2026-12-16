package workcapture

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/opsstore"
)

func TestDSHAutoSnapshotUsesSessionHeaderRealCWD(t *testing.T) {
	// Simulate DSH MCP subprocess launching with cwd=$HOME (fakeHome), while the
	// active DSH session operates inside fakeHome/projects/demo-project.
	fakeHome := t.TempDir()
	realProject := filepath.Join(fakeHome, "projects", "demo-project")
	if err := os.MkdirAll(realProject, 0o755); err != nil {
		t.Fatal(err)
	}
	dshRoot := t.TempDir()
	dataDir := t.TempDir()

	ops, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()

	now := time.Now()
	obs := NewObserver(ops, ObserverConfig{
		CWD:               fakeHome,
		Host:              HostDSH,
		DSHSessionsDir:    dshRoot,
		PollInterval:      time.Hour,
		Cooldown:          0,
		HeartbeatInterval: time.Second,
		HeartbeatMinSteps: 1,
		HeartbeatMinBytes: 1,
		AnomalyThreshold:  0.1,
		Now:               func() time.Time { return now },
	})

	// Write a live DSH session whose header declares realProject as its cwd.
	sid := "session-dsh-real-cwd-001"
	lines := []string{
		`{"type":"session","id":` + strconvQuote(sid) + `,"cwd":` + strconvQuote(realProject) + `,"delegationDepth":0}`,
		`{"type":"user/message","seq":1,"time":1,"data":{"source":{"kind":"user"},"content":[{"type":"text","text":"Run experiment audit in real project dir"}]}}`,
		`{"type":"assistant/message","seq":2,"time":2,"data":{"message":{"role":"assistant","content":[{"type":"text","text":"Auditing files in demo-project."}]}}}`,
	}
	sessionPath := createDSHFixture(t, dshRoot, sid, realProject, lines)
	future := now.Add(2 * time.Second)
	if err := os.Chtimes(sessionPath, future, future); err != nil {
		t.Fatal(err)
	}

	// 1. Direct Capture from fakeHome should resolve card.CWD to realProject.
	card, err := Capture(context.Background(), CaptureOptions{
		CWD:            fakeHome,
		Host:           HostDSH,
		DSHSessionsDir: dshRoot,
	})
	if err != nil {
		t.Fatalf("Capture failed: %v", err)
	}
	if canonicalPath(card.CWD) != canonicalPath(realProject) {
		t.Fatalf("Capture card.CWD = %q, want real session cwd %q", card.CWD, realProject)
	}

	// 2. Observer started with fakeHome should persist deterministic_snapshot under realProject, not fakeHome.
	now = future.Add(2 * time.Second)
	obs.PollOnce(context.Background())
	stats := obs.Stats()
	if stats.SavesSucceeded == 0 {
		t.Fatalf("expected observer save to succeed, got stats=%+v", stats)
	}

	snapAtReal, err := ops.ReadDeterministicSnapshot(context.Background(), realProject, "")
	if err != nil {
		t.Fatalf("ReadDeterministicSnapshot(realProject): %v", err)
	}
	if canonicalPath(snapAtReal.Root) != canonicalPath(realProject) {
		t.Fatalf("stored snapshot root = %q, want %q", snapAtReal.Root, realProject)
	}
	if snapAtReal.Host != HostDSH || snapAtReal.HostSessionID != sid {
		t.Fatalf("unexpected snapshot metadata: host=%q sid=%q", snapAtReal.Host, snapAtReal.HostSessionID)
	}

	if snapAtHome, err := ops.ReadDeterministicSnapshot(context.Background(), fakeHome, ""); !errors.Is(err, opsstore.ErrNotFound) {
		t.Fatalf("snapshot must NOT be stored under fakeHome %q when session header has valid realProject; got snap=%+v err=%v", fakeHome, snapAtHome, err)
	}
}

func TestDSHAutoSnapshotFallsBackWhenHeaderCWDUnavailable(t *testing.T) {
	parentDir := t.TempDir()
	missingChild := filepath.Join(parentDir, "deleted-subdir")
	dshRoot := t.TempDir()

	sid := "session-dsh-missing-cwd-002"
	lines := []string{
		`{"type":"session","id":` + strconvQuote(sid) + `,"cwd":` + strconvQuote(missingChild) + `,"delegationDepth":0}`,
		`{"type":"user/message","seq":1,"time":1,"data":{"source":{"kind":"user"},"content":[{"type":"text","text":"Fallback cwd test"}]}}`,
	}
	createDSHFixture(t, dshRoot, sid, missingChild, lines)

	card, err := Capture(context.Background(), CaptureOptions{
		CWD:            parentDir,
		Host:           HostDSH,
		DSHSessionsDir: dshRoot,
	})
	if err != nil {
		t.Fatalf("Capture failed: %v", err)
	}
	if canonicalPath(card.CWD) != canonicalPath(parentDir) {
		t.Fatalf("expected fallback to parentDir %q when header cwd does not exist, got %q", parentDir, card.CWD)
	}
}
