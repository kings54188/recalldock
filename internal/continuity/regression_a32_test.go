package continuity_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"recalldock.local/recalldock/internal/continuity"
)

func TestMiddleWALCorruptionFailsClosedWithoutTruncatingLaterFrames(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	scope := continuity.Scope{Host: "codex", SessionID: "wal-middle", Root: root, Lane: "recovery", ExplicitEnrolled: true}
	store, err := continuity.NewFramedWALStore(dataDir, 64)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if _, err := store.RecordEvent(scope, continuity.Record{
			OpID: fmt.Sprintf("op-%d", i), AttemptID: "a1", Kind: continuity.KindSideEffect,
			OpType: "edit", State: continuity.StatePrepared,
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	var walPath string
	if err := filepath.Walk(filepath.Join(dataDir, "runtime", "continuity"), func(p string, info os.FileInfo, err error) error {
		if err == nil && filepath.Base(p) == "wal.log" {
			walPath = p
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatal(err)
	}
	secondStart := 12 + int(binary.LittleEndian.Uint32(raw[4:8]))
	raw[secondStart] ^= 0xff
	if err := os.WriteFile(walPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	corruptBefore, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := store.LoadState(root, "recovery"); !errors.Is(err, continuity.ErrWALMiddleCorruption) {
		t.Fatalf("middle corruption with a later valid frame must fail closed, got %v", err)
	}
	brief, body, err := continuity.Reconcile(context.Background(), store, nil, root, "recovery")
	if !errors.Is(err, continuity.ErrWALMiddleCorruption) || body != nil || len(brief.Warnings) != 1 || brief.Warnings[0].Code != "MIDSTREAM_CORRUPTION" {
		t.Fatalf("reconciliation must report the corrupt journal: %+v %v", brief, err)
	}
	if _, err := store.RecordEvent(scope, continuity.Record{
		OpID: "op-4", AttemptID: "a1", Kind: continuity.KindSideEffect, OpType: "edit", State: continuity.StateDispatched,
	}, true); !errors.Is(err, continuity.ErrWALMiddleCorruption) {
		t.Fatalf("append must refuse to truncate an unknown valid suffix, got %v", err)
	}
	corruptAfter, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(corruptAfter) != string(corruptBefore) {
		t.Fatal("failed recovery modified or truncated the original WAL")
	}
}
