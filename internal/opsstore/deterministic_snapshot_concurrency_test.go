package opsstore

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestDeterministicSnapshotTableFlagConcurrentAccess(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	s, err := Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	errs := make(chan error, 16)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		i := i
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				if _, err := s.SaveDeterministicSnapshotWithOptions(context.Background(), root, DeterministicSnapshot{
					Host:          "antigravity",
					HostSessionID: fmt.Sprintf("sess-%d-%d", i, j),
					Card:          "snapshot body",
					TriggerReason: "heartbeat",
					CapturedAt:    time.Now().UTC().Format(time.RFC3339Nano),
				}, DeterministicSaveOptions{NoCreateRootMarker: true}); err != nil {
					errs <- err
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				_, _ = s.ReadDeterministicSnapshotWithOptions(context.Background(), root, "", ReadOptions{})
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent deterministic snapshot save: %v", err)
	}
}
