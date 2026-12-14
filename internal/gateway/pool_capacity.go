package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
)

const maxConcurrentLeases = 512

// leaseLimit is the effective bound for this pool. It defaults to
// maxConcurrentLeases and exists as an unexported field so tests in this package
// can exercise the boundary with a handful of synthetic leases instead of
// spawning 512 real backends. Production code never sets it, and nothing outside
// this package can: the bound is not operator-configurable.
func (p *Pool) leaseLimit() int {
	if p.maxLeases > 0 {
		return p.maxLeases
	}
	return maxConcurrentLeases
}

// reclaimIdleLeasesLocked removes leases that are provably safe to drop and
// returns them for shutdown after p.mu is released. Callers must hold p.mu.
//
// Three distinct quantities matter here, and conflating them was the mistake
// behind Issue #6:
//
//   - live leases: every entry in p.leases, each owning a backend process.
//     This is what the bound limits.
//   - in-flight references (l.refs): calls currently executing on a lease.
//   - idle but retained: a live lease with refs == 0 that was not released.
//     Pool.Call does done()+arm(), which returns refs to zero but deliberately
//     keeps the connection so a stateful backend keeps its state and its
//     tools_release token stays valid.
//
// Because idle-but-retained leases are still live leases, *serial* calls to
// distinct roots or sessions do accumulate against the bound. They are not
// reclaimed here: a healthy idle connection is a retained stateful session, and
// evicting it would silently drop backend state the caller may still need. Only
// leases that are already released, never connected, or whose process has died
// are dropped. A caller at the bound is refused and told to release explicitly.
//
// Pending connects reserve capacity too. Each pending attempt will own one
// backend process if it succeeds, so it counts against the bound exactly like a
// live lease. Without that, several concurrent connects could each observe
// len(leases) < limit, all proceed, and then all succeed — overshooting the
// bound that exists to bound backend processes.
func (p *Pool) reclaimIdleLeasesLocked() ([]*lease, error) {
	limit := p.leaseLimit()
	// releasedOrDead leases free capacity; pending ones hold a reservation.
	held := len(p.leases) + len(p.pending) + len(p.retiring) + len(p.transient)
	if held < limit {
		return nil, nil
	}
	var closing []*lease
	for token, l := range p.leases {
		l.mu.Lock()
		conn := l.conn
		drop := l.refs == 0 && (l.released || conn == nil || !conn.Alive())
		if drop {
			l.released = true
			l.pool = p
		}
		l.mu.Unlock()
		if drop {
			p.removeLeaseLocked(token)
			p.retiring[l] = struct{}{}
			closing = append(closing, l)
		}
	}
	held = len(p.leases) + len(p.pending) + len(p.retiring) + len(p.transient)
	if held-len(closing) >= limit {
		return closing, fmt.Errorf("lease_limit: %d backend connections are held (bound %d); calls in flight are never evicted, and idle stateful connections stay until released, so release ones you no longer need with tools_release and retry", held, limit)
	}
	return closing, nil
}

func randomToken() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}
