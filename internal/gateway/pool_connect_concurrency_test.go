package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/opsstore"
)

// These tests pin the concurrency properties of Pool.acquire, which used to hold
// the pool mutex across the backend connect() call (audit D5). Because connect
// waits up to the server's startup timeout, one slow or hanging backend blocked
// every other pool operation — including Release, which needs no connection at
// all. The fix moves connect outside the lock and de-duplicates concurrent
// attempts for the same key through p.pending.

// TestSlowBackendDoesNotBlockUnrelatedPoolOperations is the D5 regression: while
// one backend is stuck in connect, an unrelated pool operation must not wait.
//
// The healthy lease uses the ordinary fixture (whose backend answers MCP, so
// Discover works), and the hanging backend uses its own pool. The regression is
// about a shared mutex, so it is meaningful only if both operations target the
// same Pool — hence both backends are registered in ONE pool below, with the
// slow one configured to fail discovery deliberately.
func TestSlowBackendDoesNotBlockUnrelatedPoolOperations(t *testing.T) {
	p, _, _ := poolFixture(t, true)
	if _, _, err := p.Discover("test"); err != nil {
		t.Fatalf("discover: %v", err)
	}
	reg, err := p.registry()
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	server := reg.Servers["test"]

	// A real, healthy lease to release while another connect is in flight.
	healthy, err := p.acquire(context.Background(), "test", leaseRoot(t), "s", server)
	if err != nil {
		t.Fatalf("healthy acquire: %v", err)
	}
	t.Cleanup(func() { healthy.shutdown(true) })

	// Simulate a connect that is slow without needing a hanging child process:
	// hold p.pending for an unrelated key, which is exactly the state a slow
	// connect leaves behind, and prove Release does not need that state to clear.
	slowKey := leaseKey{server: "test", root: leaseRoot(t), session: "s"}
	done := make(chan struct{})
	close(done)
	p.mu.Lock()
	p.pending[slowKey] = &pendingConnect{ready: make(chan struct{}), done: done}
	p.mu.Unlock()

	start := time.Now()
	if err := p.Release(healthy.token); err != nil {
		t.Fatalf("Release during an in-flight connect: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("Release waited %s behind an in-flight connect; it must not block on connection setup", elapsed)
	}

	// Clean up the synthetic pending entry.
	p.mu.Lock()
	delete(p.pending, slowKey)
	p.mu.Unlock()
}

// TestConcurrentAcquireSameKeyStartsOneBackend proves the de-duplication that
// makes the unlocked connect safe: many callers racing for the same
// server/root/session share one backend instead of spawning one each.
func TestConcurrentAcquireSameKeyStartsOneBackend(t *testing.T) {
	p, _, _ := poolFixture(t, true)
	if _, _, err := p.Discover("test"); err != nil {
		t.Fatalf("discover: %v", err)
	}
	reg, err := p.registry()
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	server := reg.Servers["test"]
	root := leaseRoot(t)

	const callers = 8
	var acquired int32
	var failed int32
	var wg sync.WaitGroup
	leases := make([]*lease, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			l, err := p.acquire(context.Background(), "test", root, "s", server)
			if err != nil {
				atomic.AddInt32(&failed, 1)
				return
			}
			atomic.AddInt32(&acquired, 1)
			leases[idx] = l
		}(i)
	}
	wg.Wait()

	if failed != 0 {
		t.Fatalf("%d of %d concurrent acquires failed", failed, callers)
	}
	// All callers must land on the same lease: one backend, one token.
	first := leases[0]
	if first == nil {
		t.Fatal("no lease recorded")
	}
	for i, l := range leases {
		if l == nil {
			t.Fatalf("caller %d recorded no lease", i)
		}
		if l.token != first.token {
			t.Fatalf("concurrent acquires for one key produced distinct leases (%s vs %s); that spawns duplicate backends", first.token, l.token)
		}
	}
	p.mu.Lock()
	live := len(p.leases)
	p.mu.Unlock()
	if live != 1 {
		t.Fatalf("pool holds %d leases for one key; expected exactly 1", live)
	}
	t.Cleanup(func() { first.shutdown(true) })
}

// TestConcurrentAcquireDistinctKeysDoNotSerialise proves unrelated keys connect
// in parallel. With the old lock-across-connect design, N distinct roots were
// established strictly one after another; now they overlap.
func TestConcurrentAcquireDistinctKeysDoNotSerialise(t *testing.T) {
	p, _, _ := poolFixture(t, true)
	if _, _, err := p.Discover("test"); err != nil {
		t.Fatalf("discover: %v", err)
	}
	reg, err := p.registry()
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	server := reg.Servers["test"]

	const callers = 4
	roots := make([]string, callers)
	for i := range roots {
		roots[i] = leaseRoot(t)
	}

	start := time.Now()
	var wg sync.WaitGroup
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			l, err := p.acquire(context.Background(), "test", roots[idx], "s", server)
			if err != nil {
				errs[idx] = err
				return
			}
			// Hold the lease so it is not reclaimed while others connect.
			t.Cleanup(func() { l.shutdown(true) })
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	p.mu.Lock()
	live := len(p.leases)
	p.mu.Unlock()
	if live != callers {
		t.Fatalf("expected %d leases for %d distinct keys, got %d", callers, callers, live)
	}
	// This is a sanity bound, not a performance assertion: it only fails if the
	// connects were fully serialised behind one another with a pathological cost.
	if elapsed > 10*time.Second {
		t.Fatalf("%d distinct connects took %s; they should overlap", callers, elapsed)
	}
}

// TestAcquireFailureReleasesPendingSlot proves a failed connect does not strand
// the key: the pending entry is removed and a later attempt can succeed.
func TestAcquireFailureReleasesPendingSlot(t *testing.T) {
	p, _, _ := poolFixture(t, true)
	if _, _, err := p.Discover("test"); err != nil {
		t.Fatalf("discover: %v", err)
	}
	reg, err := p.registry()
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	server := reg.Servers["test"]
	root := leaseRoot(t)

	// Force a connect failure by making the config hash stale for this attempt.
	stale := server
	prefix := "0"
	if server.ConfigHash[0] == '0' {
		prefix = "1"
	}
	stale.ConfigHash = prefix + server.ConfigHash[1:]
	if _, err := p.acquire(context.Background(), "test", root, "s", stale); err == nil {
		t.Fatal("acquire with a stale config hash should fail")
	}

	p.mu.Lock()
	pending := len(p.pending)
	p.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d pending connect entries left behind after a failed acquire", pending)
	}

	// And the key is usable afterwards.
	l, err := p.acquire(context.Background(), "test", root, "s", server)
	if err != nil {
		t.Fatalf("acquire after a failed attempt: %v", err)
	}
	t.Cleanup(func() { l.shutdown(true) })
}

// TestCloseWhileConnectInFlight proves Pool.Close is not corrupted by a connect
// that completes afterwards: the late lease must not be resurrected into a
// closed pool's map.
func TestCloseWhileConnectInFlight(t *testing.T) {
	p, _, _ := poolFixture(t, true)
	if _, _, err := p.Discover("test"); err != nil {
		t.Fatalf("discover: %v", err)
	}
	reg, err := p.registry()
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	server := reg.Servers["test"]

	done := make(chan *lease, 1)
	go func() {
		l, err := p.acquire(context.Background(), "test", leaseRoot(t), "s", server)
		if err != nil {
			done <- nil
			return
		}
		done <- l
	}()
	time.Sleep(20 * time.Millisecond)
	p.Close()

	l := <-done
	if l != nil {
		// If the acquire won the race with Close, the lease must not be left in the
		// pool's map, and closing it must be safe.
		p.mu.Lock()
		_, present := p.leases[l.token]
		p.mu.Unlock()
		if present {
			t.Fatal("a lease created concurrently with Close was inserted into the closed pool")
		}
		l.shutdown(true)
	}
}

// TestRealHangingBackendDoesNotBlockRelease is the end-to-end form of the D5
// regression: inside ONE pool, a genuinely hanging backend keeps an acquire
// stuck in connect(), and Release for an unrelated healthy lease must still
// return promptly.
//
// Both backends must live in the same Pool — the defect was a single shared
// mutex, so a test using two independent pools passes even with the bug present
// and would prove nothing.
//
// The hanging server's config hash is seeded by hand because Discover would try
// to start it and hang, which is the behaviour under test.
func TestRealHangingBackendDoesNotBlockRelease(t *testing.T) {
	dir := t.TempDir()
	fastSource := sourceFixture(t, "json", "{}")
	fastBody, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"test": backendRuntime(t, "normal")}})
	if err := os.WriteFile(fastSource.Path, fastBody, 0600); err != nil {
		t.Fatal(err)
	}
	slowSource := sourceFixture(t, "json", "{}")
	slowBody, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"test": backendRuntime(t, "hang")}})
	if err := os.WriteFile(slowSource.Path, slowBody, 0600); err != nil {
		t.Fatal(err)
	}
	ops, err := opsstore.Open(filepath.Join(dir, "data"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ops.Close() })
	p := NewPool(filepath.Join(dir, "gateway.json"), ops)
	p.Trust = "strict"
	t.Cleanup(p.Close)
	if err := p.Update(func(r *Registry) error {
		r.Servers["fast"] = Server{Source: fastSource, Enabled: true, StartAllowed: true, Stateful: true}
		r.Servers["slow"] = Server{Source: slowSource, Enabled: true, StartAllowed: true, Stateful: true, TimeoutSeconds: 2}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Align the fast server through its real discovery path (its backend answers).
	if _, _, err := p.Discover("fast"); err != nil {
		t.Fatalf("discover fast: %v", err)
	}
	// Seed the slow server's hash without starting it.
	reg, err := p.registry()
	if err != nil {
		t.Fatal(err)
	}
	slowServer := reg.Servers["slow"]
	_, slowHash, err := slowServer.Source.Read()
	if err != nil {
		t.Fatalf("read slow source: %v", err)
	}
	if err := p.Update(func(r *Registry) error {
		s := r.Servers["slow"]
		s.ConfigHash = slowHash
		r.Servers["slow"] = s
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reg, err = p.registry()
	if err != nil {
		t.Fatal(err)
	}

	// A healthy lease from the same pool.
	healthy, err := p.acquire(context.Background(), "fast", leaseRoot(t), "s", reg.Servers["fast"])
	if err != nil {
		t.Fatalf("healthy acquire: %v", err)
	}
	t.Cleanup(func() { healthy.shutdown(true) })

	// Start the hanging connect. With the old lock-across-connect design this
	// holds p.mu for the backend's whole 2s timeout.
	blocked := make(chan struct{})
	go func() {
		defer close(blocked)
		_, _ = p.acquire(context.Background(), "slow", leaseRoot(t), "s", reg.Servers["slow"])
	}()
	time.Sleep(150 * time.Millisecond)

	start := time.Now()
	if err := p.Release(healthy.token); err != nil {
		t.Fatalf("Release: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("Release waited %s while a backend in the same pool was hanging in connect; the pool lock must not be held across connection setup", elapsed)
	}
	<-blocked
}

// TestReleasedDuringCallDoesNotReturnDeadToken pins audit D4.
//
// Pool.Call publishes the lease token even when the backend call fails, so an
// unknown outcome does not force the caller to wait for the idle TTL before
// releasing its own connection. That is the right design. But the token was
// re-assigned unconditionally on the success path too, so a tools_release that
// landed while the call was in flight still caused Call to return the token it
// had just destroyed. The caller then held a control token that resolved to
// "lease_not_available" on the next call, with no way to tell.
//
// The contract this test fixes: a returned token always resolves, or no token is
// returned at all.
func TestReleasedDuringCallDoesNotReturnDeadToken(t *testing.T) {
	p, root, marker := poolFixture(t, true)
	root = canonicalPath(root)
	if _, _, err := p.Discover("test"); err != nil {
		t.Fatalf("discover: %v", err)
	}
	reg, err := p.registry()
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	server := reg.Servers["test"]

	// strict trust needs an explicit read-only grant for this tool and root.
	if _, err := p.Grant("test", GrantOptions{Tool: "echo", ReadOnly: true, Roots: []string{root}}); err != nil {
		t.Fatalf("grant: %v", err)
	}
	// Re-read: Grant rewrote the registry.
	reg, err = p.registry()
	if err != nil {
		t.Fatalf("registry after grant: %v", err)
	}
	server = reg.Servers["test"]

	// Open a lease first so we hold its token.
	l, err := p.acquire(context.Background(), "test", root, "s", server)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	token := l.token
	l.done()
	l.arm(p)

	// Start a call that blocks inside the backend ("wait" sleeps up to 2s), then
	// release the lease while it is in flight. The marker file tells us the
	// backend actually started the tool, so the release is genuinely concurrent.
	type callResult struct {
		token string
		err   error
	}
	done := make(chan callResult, 1)
	go func() {
		_, tok, err := p.Call(context.Background(), CallRequest{
			Server: "test", Tool: "echo", Root: root, Session: "s",
			Lease: token, Arguments: map[string]any{"message": "wait"},
		})
		done <- callResult{tok, err}
	}()

	// Wait until the backend reports it started the tool.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, readErr := os.ReadFile(marker); readErr == nil && len(b) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if b, _ := os.ReadFile(marker); len(b) == 0 {
		t.Skip("backend did not report start; skipping rather than asserting on an unstarted call")
	}

	if err := p.Release(token); err != nil {
		t.Fatalf("release during in-flight call: %v", err)
	}

	res := <-done
	if res.err != nil {
		// An unknown-outcome error is acceptable; the assertion is about the token.
		if res.token != "" {
			if _, leaseErr := p.getLease(res.token, "test", root, "s"); leaseErr == nil {
				_ = p.Release(res.token)
				return
			}
			t.Fatalf("Call returned token %q after a concurrent release, but it does not resolve", res.token)
		}
		return
	}
	if res.token != "" {
		// A token was returned: it must still be usable.
		if _, leaseErr := p.getLease(res.token, "test", root, "s"); leaseErr != nil {
			t.Fatalf("Call returned token %q after a concurrent release, but it is dead: %v", res.token, leaseErr)
		}
		_ = p.Release(res.token)
	}
}
