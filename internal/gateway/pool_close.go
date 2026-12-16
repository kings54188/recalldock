package gateway

// Close terminates every backend process/connection owned by this gateway and
// waits for in-flight connection attempts to finish terminating theirs.
//
// It marks the pool closed first so no connect can publish a lease afterwards.
// Draining leases and cancelling pending attempts both happen under p.mu, and
// released is set there rather than in a later shutdown: a Call finishing during
// the drain must not observe "not released" for a lease the pool already dropped,
// or it would publish a token that getLease immediately rejects (D4).
//
// Pending connects are cancelled and waited for. Leaving them to finish on their
// own meant Close could return while a child process was still starting up, and
// that child would outlive the gateway as an orphan — the same process leak this
// change set is meant to prevent, just triggered one step earlier.
func (p *Pool) Close() {
	p.mu.Lock()
	p.closed = true
	leases := make([]*lease, 0, len(p.leases)+len(p.retiring))
	for _, l := range p.leases {
		leases = append(leases, l)
	}
	for l := range p.retiring {
		leases = append(leases, l)
	}
	p.leases = map[string]*lease{}
	p.leaseByKey = map[leaseKey]*lease{}
	p.retiring = map[*lease]struct{}{}
	// Mark released inside the same critical section as the drain.
	for _, l := range leases {
		l.mu.Lock()
		l.released = true
		l.pool = p
		l.mu.Unlock()
	}
	pending := make([]*pendingConnect, 0, len(p.pending))
	for _, pc := range p.pending {
		pc.invalidated = true
		pending = append(pending, pc)
	}
	transient := make([]*transientConnect, 0, len(p.transient))
	for op := range p.transient {
		transient = append(transient, op)
	}
	p.mu.Unlock()

	// Cancel connects first; process termination for published leases can take its
	// full bounded shutdown interval and must not delay pending cancellation.
	for _, pc := range pending {
		if pc.cancel != nil {
			pc.cancel()
		}
	}
	for _, op := range transient {
		op.cancel()
	}
	for _, l := range leases {
		l.shutdown(true)
	}
	// ready only means callers can observe the result. done closes after a late
	// connection has either been published or fully shut down.
	for _, pc := range pending {
		<-pc.done
	}
	for _, op := range transient {
		<-op.done
	}
}
