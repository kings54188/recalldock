package opsstore

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/worklog"
)

func TestLegacyOperationsDBWithoutDeterministicSnapshotsTableRemainsReadable(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()

	s, err := Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	cp := Checkpoint{
		Checkpoint: worklog.Checkpoint{Goal: "Legacy task", Summary: "Still readable"},
		Status:     "active",
	}
	if _, err := s.Save(root, "legacy", 0, cp); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Drop deterministic_snapshots to simulate a pre-Phase-1 schema v2 operations.db.
	rawDB, err := sql.Open("sqlite", filepath.Join(dataDir, "operations.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec("DROP TABLE deterministic_snapshots"); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()

	ro, err := Open(dataDir, false)
	if err != nil {
		t.Fatalf("read-only open of legacy v2 DB failed: %v", err)
	}
	defer ro.Close()

	snap, err := ro.Read(root, "legacy", 0)
	if err != nil {
		t.Fatalf("Read on legacy v2 DB failed: %v", err)
	}
	if snap.Checkpoint.Goal != "Legacy task" || snap.DeterministicSnapshot != nil {
		t.Fatalf("unexpected legacy read result: %+v", snap)
	}
	if _, err := ro.Read(root, "absent", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for absent lane on legacy DB, got %v", err)
	}
}

func TestSaveDeterministicSnapshotRejectsUnredactedSecrets(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	s, err := Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	_, err = s.SaveDeterministicSnapshot(context.Background(), root, DeterministicSnapshot{
		Host:       "antigravity",
		Card:       "leaked token ghp_" + strings.Repeat("a", 24),
		CapturedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err == nil {
		t.Fatal("expected SaveDeterministicSnapshot to reject unredacted secret")
	}
}

func TestEncodeSnapshotL2GracefullyBoundsLargeFormalPlusSafetyNet(t *testing.T) {
	snap := Snapshot{
		Root:       "/tmp/example",
		Lane:       "big",
		ID:         1,
		Generation: 3,
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
		Checkpoint: Checkpoint{
			Checkpoint: worklog.Checkpoint{
				Goal:    "Large formal checkpoint",
				Summary: "Bounded formal summary",
				Details: strings.Repeat("formal-detail-line\n", 450), // ~8.5 KiB
			},
			Status: "active",
		},
		DeterministicSnapshot: &DeterministicSnapshot{
			Kind:        KindDeterministicSnapshot,
			Host:        "dsh",
			Card:        strings.Repeat("snapshot-card-line\n", 260), // ~4.9 KiB -> combined > 12 KiB
			CharCount:   4940,
			CapturedAt:  time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano),
			StaleFormal: true,
		},
	}
	body, err := EncodeSnapshot(snap, "l2")
	if err != nil {
		t.Fatalf("EncodeSnapshot(l2) should gracefully trim safety net instead of failing: %v", err)
	}
	if len(body) > DetailLimit {
		t.Fatalf("L2 output exceeded DetailLimit: %d > %d", len(body), DetailLimit)
	}
}

func TestReadExcludeSlotKeyAndOrderByCapturedAt(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	s, err := Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	// Session A (older) and Session B (newer) saved under unscoped session slots.
	_, err = s.SaveDeterministicSnapshotWithOptions(context.Background(), root, DeterministicSnapshot{
		Host:          "antigravity",
		HostSessionID: "sess-a",
		Goal:          "Session A goal",
		Summary:       "Session A summary",
		Card:          "HANDOFF_TOKEN_FROM_SESSION_A",
		TriggerReason: "exit_rescue",
		CapturedAt:    base.Format(time.RFC3339Nano),
	}, DeterministicSaveOptions{NoCreateRootMarker: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.SaveDeterministicSnapshotWithOptions(context.Background(), root, DeterministicSnapshot{
		Host:          "antigravity",
		HostSessionID: "sess-b",
		Goal:          "Session B goal",
		Summary:       "Session B summary",
		Card:          "SELF_TOKEN_FROM_SESSION_B",
		TriggerReason: "heartbeat",
		CapturedAt:    base.Add(5 * time.Minute).Format(time.RFC3339Nano),
	}, DeterministicSaveOptions{NoCreateRootMarker: true})
	if err != nil {
		t.Fatal(err)
	}

	// Excluding Session B must return Session A both via ReadDeterministicSnapshotWithOptions and ReadWithOptions.
	ds, err := s.ReadDeterministicSnapshotWithOptions(context.Background(), root, "", ReadOptions{
		ExcludeSlotKey: "session:antigravity:sess-b",
	})
	if err != nil {
		t.Fatalf("ReadDeterministicSnapshotWithOptions failed: %v", err)
	}
	if ds.SlotKey != "session:antigravity:sess-a" || !strings.Contains(ds.Card, "HANDOFF_TOKEN_FROM_SESSION_A") {
		t.Fatalf("expected Session A snapshot when excluding Session B, got %+v", ds)
	}

	snap, err := s.ReadWithOptions(context.Background(), root, "default", 0, ReadOptions{
		ExcludeSlotKey: "session:antigravity:sess-b",
	})
	if err != nil {
		t.Fatalf("ReadWithOptions failed: %v", err)
	}
	if snap.DeterministicSnapshot == nil || snap.DeterministicSnapshot.SlotKey != "session:antigravity:sess-a" {
		t.Fatalf("ReadWithOptions returned wrong snapshot: %+v", snap.DeterministicSnapshot)
	}

	// Explicit --lane capture remains directly addressable even when ExcludeSlotKey is set.
	_, err = s.SaveDeterministicSnapshotWithOptions(context.Background(), root, DeterministicSnapshot{
		Lane:          "pinned-lane",
		Host:          "antigravity",
		HostSessionID: "sess-b",
		Card:          "EXPLICIT_LANE_CARD",
		TriggerReason: "manual",
		CapturedAt:    base.Add(6 * time.Minute).Format(time.RFC3339Nano),
	}, DeterministicSaveOptions{NoCreateRootMarker: true})
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := s.ReadDeterministicSnapshotWithOptions(context.Background(), root, "pinned-lane", ReadOptions{
		ExcludeSlotKey: "session:antigravity:sess-b",
	})
	if err != nil || pinned.SlotKey != "lane:pinned-lane" {
		t.Fatalf("explicit lane lookup failed: err=%v ds=%+v", err, pinned)
	}
}

func TestReadExcludeSelfDoesNotFalseAlarmStaleFormalCheckpoint(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	s, err := Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	cp := Checkpoint{
		Checkpoint: worklog.Checkpoint{Goal: "Formal goal", Summary: "Up-to-date formal summary"},
		Status:     "active",
	}
	savedFormal, err := s.Save(root, "main", 0, cp)
	if err != nil {
		t.Fatal(err)
	}

	// Only the current session itself writes a newer deterministic snapshot.
	newerTime := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339Nano)
	_, err = s.SaveDeterministicSnapshotWithOptions(context.Background(), root, DeterministicSnapshot{
		Host:          "antigravity",
		HostSessionID: "sess-current",
		Card:          "CURRENT_SESSION_HEARTBEAT",
		TriggerReason: "heartbeat",
		CapturedAt:    newerTime,
	}, DeterministicSaveOptions{NoCreateRootMarker: true})
	if err != nil {
		t.Fatal(err)
	}

	// With ExcludeSlotKey set to current session, ReadWithOptions must NOT attach
	// its own heartbeat or falsely mark stale_formal_checkpoint.
	snap, err := s.ReadWithOptions(context.Background(), root, "main", 0, ReadOptions{
		ExcludeSlotKey: "session:antigravity:sess-current",
	})
	if err != nil {
		t.Fatalf("ReadWithOptions failed: %v", err)
	}
	if snap.Generation != savedFormal.Generation {
		t.Fatalf("unexpected generation: got %d want %d", snap.Generation, savedFormal.Generation)
	}
	if snap.DeterministicSnapshot != nil {
		t.Fatalf("expected no stale_formal_checkpoint attachment from own session, got %+v", snap.DeterministicSnapshot)
	}
}

func TestHistoryIncludesRecentDeterministicSnapshotsUpToFive(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	s, err := Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Empty workspace with neither formal checkpoints nor snapshots still returns ErrNotFound.
	if _, err := s.History(root, "default", 0, 5); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on empty workspace, got %v", err)
	}

	base := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	for i := 1; i <= 7; i++ {
		_, err := s.SaveDeterministicSnapshotWithOptions(context.Background(), root, DeterministicSnapshot{
			Host:          "antigravity",
			HostSessionID: "sess-" + string(rune('0'+i)),
			Card:          "snapshot body #" + string(rune('0'+i)),
			CharCount:     100 + i,
			AnomalyScore:  float64(i) * 0.1,
			TriggerReason: "heartbeat",
			CapturedAt:    base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339Nano),
		}, DeterministicSaveOptions{NoCreateRootMarker: true})
		if err != nil {
			t.Fatal(err)
		}
	}

	// Even before any formal checkpoint exists, History surfaces up to 5 latest snapshots.
	page, err := s.History(root, "default", 0, 5)
	if err != nil {
		t.Fatalf("History with deterministic snapshots failed: %v", err)
	}
	if len(page.Tasks) != 0 || len(page.DeterministicSnapshots) != 5 {
		t.Fatalf("expected 0 formal tasks and 5 deterministic snapshots, got tasks=%d snaps=%d", len(page.Tasks), len(page.DeterministicSnapshots))
	}
	if page.DeterministicSnapshots[0].SlotKey != "session:antigravity:sess-7" ||
		page.DeterministicSnapshots[4].SlotKey != "session:antigravity:sess-3" {
		t.Fatalf("unexpected snapshot ordering: %+v", page.DeterministicSnapshots)
	}

	// Add a formal checkpoint and verify both formal history and snapshot metadata coexist.
	if _, err := s.Save(root, "default", 0, Checkpoint{
		Checkpoint: worklog.Checkpoint{Goal: "Formal history item", Summary: "Formal summary"},
		Status:     "active",
	}); err != nil {
		t.Fatal(err)
	}
	page, err = s.History(root, "default", 0, 5)
	if err != nil {
		t.Fatalf("History with formal+snapshots failed: %v", err)
	}
	if len(page.Tasks) != 1 || len(page.DeterministicSnapshots) != 5 {
		t.Fatalf("expected 1 formal task and 5 snapshots, got tasks=%d snaps=%d", len(page.Tasks), len(page.DeterministicSnapshots))
	}
	body, err := EncodeTasks(page, true)
	if err != nil {
		t.Fatalf("EncodeTasks failed: %v", err)
	}
	if len(body) > SummaryLimit {
		t.Fatalf("encoded history exceeded SummaryLimit: %d > %d", len(body), SummaryLimit)
	}
}
