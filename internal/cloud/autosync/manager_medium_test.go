package autosync

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/store"
)

type releaseTrackingStore struct {
	*fakeLocalStore
	released atomic.Int32
}

func (s *releaseTrackingStore) ReleaseSyncLease(targetKey, owner string) error {
	s.released.Add(1)
	return s.fakeLocalStore.ReleaseSyncLease(targetKey, owner)
}

// TestManagerStopWaitsForRunCleanup verifies Stop never returns before an
// in-flight Run has finished its deferred cleanup (lease release). Repeating
// the start/stop handshake exercises the window between publishing cancelFn and
// registering the WaitGroup worker.
func TestManagerStopWaitsForRunCleanup(t *testing.T) {
	cfg := DefaultConfig()
	cfg.PollInterval = time.Hour
	cfg.DebounceDuration = time.Hour

	for i := 0; i < 500; i++ {
		ls := &releaseTrackingStore{fakeLocalStore: newFakeLocalStore()}
		tr := newFakeTransport()
		mgr := New(ls, tr, cfg)
		go mgr.Run(context.Background())

		deadline := time.Now().Add(2 * time.Second)
		for {
			mgr.mu.RLock()
			started := mgr.cancelFn != nil
			mgr.mu.RUnlock()
			if started {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("Run did not publish cancelFn")
			}
			runtime.Gosched()
		}
		mgr.Stop()
		if ls.released.Load() == 0 {
			t.Fatalf("iteration %d: Stop returned before Run released its lease", i)
		}
	}
}

func TestManagerComputeBackoffOverflowIsClamped(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BaseBackoff = time.Second
	cfg.MaxBackoff = 5 * time.Minute
	cfg.MaxConsecutiveFailures = 1000
	mgr := New(newFakeLocalStore(), newFakeTransport(), cfg)

	for _, failures := range []int{0, 1, 10, 29, 35, 64, 1000} {
		for i := 0; i < 20; i++ {
			got := mgr.computeBackoff(failures)
			if got < cfg.BaseBackoff/2 || got > cfg.MaxBackoff {
				t.Fatalf("failures=%d: backoff %v outside [%v,%v]", failures, got, cfg.BaseBackoff/2, cfg.MaxBackoff)
			}
		}
	}

	cfg.BaseBackoff = time.Minute
	cfg.MaxBackoff = 5 * time.Minute
	mgr = New(newFakeLocalStore(), newFakeTransport(), cfg)
	if got := mgr.computeBackoff(35); got < cfg.BaseBackoff/2 || got > cfg.MaxBackoff {
		t.Fatalf("large base failures=35: backoff %v out of bounds", got)
	}
}

func TestPullRejectsHasMoreWithoutCursorProgress(t *testing.T) {
	t.Run("empty batch", func(t *testing.T) {
		ls := newFakeLocalStore()
		tr := newFakeTransport()
		tr.pullResult = &PullMutationsResponse{HasMore: true}
		mgr := New(ls, tr, DefaultConfig())
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := mgr.pull(ctx)
		if err == nil || !strings.Contains(err.Error(), "no cursor progress") {
			t.Fatalf("pull error = %v, want cursor progress error", err)
		}
		if calls := atomic.LoadInt32(&tr.pullCalls); calls != 1 {
			t.Fatalf("pull transport calls = %d, want 1", calls)
		}
	})

	t.Run("stale seq", func(t *testing.T) {
		ls := newFakeLocalStore()
		ls.syncState.LastPulledSeq = 5
		tr := newFakeTransport()
		tr.pullResult = &PullMutationsResponse{
			Mutations: []PulledMutation{{Seq: 3, Project: "p", Entity: store.SyncEntityRelation, EntityKey: "k", Op: store.SyncOpUpsert, Payload: []byte(`{}`)}},
			HasMore:   true,
		}
		mgr := New(ls, tr, DefaultConfig())
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := mgr.pull(ctx)
		if err == nil || !strings.Contains(err.Error(), "no cursor progress") {
			t.Fatalf("pull error = %v, want cursor progress error", err)
		}
		if err != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			t.Fatalf("pull looped instead of returning progress error: %v", err)
		}
	})
}
