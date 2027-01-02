package gateway

import (
	"context"
	"time"
)

func (l *lease) shutdown(force bool) {
	l.mu.Lock()
	l.released = true
	if l.timer != nil {
		l.timer.Stop()
	}
	conn := l.conn
	closeNow := l.refs == 0 || force || conn == nil
	pool := l.pool
	l.mu.Unlock()
	// A lease that never finished acquiring has no connection; shutdown is
	// still the right call for it, so tolerate the nil rather than panic.
	if closeNow && conn != nil {
		conn.Close()
	}
	if closeNow && pool != nil {
		pool.finishRetiring(l)
	}
}

func (l *lease) done() {
	l.mu.Lock()
	if l.refs > 0 {
		l.refs--
	}
	closeNow := l.refs == 0 && l.released
	conn := l.conn
	pool := l.pool
	l.mu.Unlock()
	if closeNow && conn != nil {
		conn.Close()
	}
	if closeNow && pool != nil {
		pool.finishRetiring(l)
	}
}

func (l *lease) arm(p *Pool) {
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return
	}
	if l.timer != nil {
		l.timer.Stop()
	}
	l.timerEpoch++
	epoch := l.timerEpoch
	l.timer = time.AfterFunc(p.IdleTTL, func() {
		p.mu.Lock()
		l.mu.Lock()
		idle := l.timerEpoch == epoch && l.refs == 0 && !l.released
		if idle {
			l.released = true
			l.pool = p
			p.removeLeaseLocked(l.token)
			p.retiring[l] = struct{}{}
		}
		conn := l.conn
		l.mu.Unlock()
		p.mu.Unlock()
		if idle && conn != nil {
			conn.Close()
		}
		if idle {
			p.finishRetiring(l)
		}
	})
	l.mu.Unlock()
}

// acquire returns a referenced lease for (serverID, root, session), starting a
// backend if none is live.
//
// Connecting a backend can take as long as the backend's startup timeout. This
// used to happen while holding p.mu, so one slow or hanging backend blocked
// every other caller — including tools_release, which needs no connection at
// all (audit D5). The connection is now established outside the lock.
//
// Doing that naively would let two concurrent callers for the same key spawn
// two backends for one logical lease, so attempts are registered in p.pending
// first: the winner connects, the others wait on its result and share it. That
// keeps "one backend per server/root/session" without serialising unrelated
// keys.
func (p *Pool) acquire(ctx context.Context, serverID, root, session string, server Server) (*lease, error) {
	if ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	key := leaseKey{server: serverID, root: root, session: session}
	p.mu.Lock()
	generation := p.serverGeneration[serverID]
	knownHash, tracked := p.serverConfigHash[serverID]
	p.mu.Unlock()
	if tracked && knownHash != server.ConfigHash {
		return nil, ErrChanged
	}

	for {
		if ctx.Err() != nil {
			return nil, ErrUnavailable
		}
		p.mu.Lock()
		if p.closed || p.serverGeneration[serverID] != generation {
			p.mu.Unlock()
			return nil, ErrUnavailable
		}
		// Leases removed here are shut down after p.mu is released: shutdown can
		// terminate a process, and doing that while holding the pool lock would
		// reintroduce the stall this change set removed (a backend that ignores
		// SIGTERM blocks the pool for its whole kill timeout).
		var retire []*lease
		var forceClose []*lease
		// Reuse a live lease for this key, exactly as before.
		if indexed := p.leaseByKey[key]; indexed != nil {
			if indexed.configHash == server.ConfigHash {
				indexed.mu.Lock()
				conn := indexed.conn
				usable := !indexed.released && conn != nil && conn.Alive()
				if usable {
					indexed.refs++
					indexed.adopted = true
					indexed.mu.Unlock()
					p.mu.Unlock()
					return indexed, nil
				}
				indexed.released = true
				indexed.pool = p
				indexed.mu.Unlock()
				p.removeLeaseLocked(indexed.token)
				p.retiring[indexed] = struct{}{}
				forceClose = append(forceClose, indexed)
			} else {
				p.removeLeaseLocked(indexed.token)
				indexed.mu.Lock()
				indexed.released = true
				indexed.pool = p
				indexed.mu.Unlock()
				p.retiring[indexed] = struct{}{}
				retire = append(retire, indexed)
			}
		} else {
			for _, l := range p.leases {
				if l.server != serverID || l.root != root || l.session != session {
					continue
				}
				if l.configHash != server.ConfigHash {
					p.removeLeaseLocked(l.token)
					l.mu.Lock()
					l.released = true
					l.pool = p
					l.mu.Unlock()
					p.retiring[l] = struct{}{}
					retire = append(retire, l)
					continue
				}
				l.mu.Lock()
				conn := l.conn
				usable := !l.released && conn != nil && conn.Alive()
				if usable {
					l.refs++
					l.adopted = true
					l.mu.Unlock()
					p.mu.Unlock()
					return l, nil
				}
				l.released = true
				l.pool = p
				l.mu.Unlock()
				// Do not leave a dead lease addressable by its old token. A dead
				// backend cannot finish an in-flight tool, so its cleanup is forced.
				p.removeLeaseLocked(l.token)
				p.retiring[l] = struct{}{}
				forceClose = append(forceClose, l)
			}
		}
		if len(retire) > 0 || len(forceClose) > 0 {
			p.mu.Unlock()
			for _, l := range retire {
				// Configuration drift retires the old connection for new calls but
				// preserves tools already executing on it.
				l.shutdown(false)
			}
			for _, l := range forceClose {
				l.shutdown(true)
			}
			continue
		}

		if !server.StartAllowed {
			p.mu.Unlock()
			return nil, ErrApproval
		}
		// A caller that joins an existing pending attempt consumes no extra capacity:
		// it shares the lease that attempt is already creating. So the join must be
		// checked before the bound is enforced, otherwise a caller at the limit with a
		// perfectly good in-flight attempt for its own key is told to go release
		// somebody else's connection.
		// Another caller is already connecting this exact key. Wait for it rather
		// than opening a second backend, then re-evaluate: its result may be
		// reusable, or it may have failed and we start our own attempt.
		if pending, ok := p.pending[key]; ok {
			joined := pending
			joined.waiters++
			p.mu.Unlock()
			select {
			case <-joined.ready:
			case <-ctx.Done():
			}
			p.mu.Lock()
			joined.waiters--
			joinedErr := joined.err
			invalidated := joined.invalidated
			if ctx.Err() == nil && joinedErr == nil && !invalidated && !p.closed && p.serverGeneration[serverID] == generation && joined.lease != nil && p.leases[joined.lease.token] == joined.lease && joined.lease.configHash == server.ConfigHash {
				claimed := joined.lease
				claimed.mu.Lock()
				usable := !claimed.released && claimed.conn != nil && claimed.conn.Alive()
				if usable {
					claimed.refs++
					claimed.adopted = true
					claimed.mu.Unlock()
					p.mu.Unlock()
					return claimed, nil
				}
				claimed.mu.Unlock()
			}
			cancelShared := ctx.Err() != nil && joined.ownerCanceled && joined.waiters == 0
			var abandon *lease
			if cancelShared && joined.ownerReleased && joined.lease != nil && p.leases[joined.lease.token] == joined.lease {
				joined.lease.mu.Lock()
				if !joined.lease.adopted && joined.lease.refs == 0 && !joined.lease.released {
					abandon = joined.lease
					p.removeLeaseLocked(abandon.token)
					abandon.released = true
					abandon.pool = p
					p.retiring[abandon] = struct{}{}
				}
				joined.lease.mu.Unlock()
			}
			p.mu.Unlock()
			if cancelShared && joined.cancel != nil {
				joined.cancel()
			}
			if abandon != nil {
				abandon.shutdown(false)
			}
			if ctx.Err() != nil {
				return nil, ErrUnavailable
			}
			if joinedErr != nil {
				// A normal connect failure belongs to its owner, so a healthy waiter
				// retries through a fresh shared attempt. Server or pool invalidation
				// is authoritative and must not be retried with the stale Server value.
				if invalidated {
					return nil, joinedErr
				}
				continue
			}
			// Fall through to the reuse path with the finished lease available.
			continue
		}

		reclaimed, reclaimErr := p.reclaimIdleLeasesLocked()
		if len(reclaimed) > 0 {
			p.mu.Unlock()
			for _, l := range reclaimed {
				l.shutdown(true)
			}
			continue
		}
		if reclaimErr != nil {
			p.mu.Unlock()
			return nil, reclaimErr
		}

		// Claim the connect before releasing p.mu so its capacity reservation is
		// visible atomically with the limit check.
		connectCtx, cancelConnect := context.WithCancel(context.WithoutCancel(ctx))
		pending := &pendingConnect{
			ready:  make(chan struct{}),
			done:   make(chan struct{}),
			cancel: cancelConnect,
		}
		p.pending[key] = pending
		p.mu.Unlock()
		go func() {
			select {
			case <-ctx.Done():
				p.mu.Lock()
				pending.ownerCanceled = true
				cancelShared := pending.waiters == 0
				p.mu.Unlock()
				if cancelShared {
					cancelConnect()
				}
			case <-pending.done:
			}
		}()
		for _, l := range reclaimed {
			l.shutdown(true)
		}

		func() {
			defer close(pending.done)
			lease, err := p.connectLease(connectCtx, key, server)
			if err == nil && lease != nil && p.testPendingTransition != nil {
				p.testPendingTransition("connected", lease)
			}
			cancelConnect()

			p.mu.Lock()
			delete(p.pending, key)
			pending.err = err
			ownerCanceled := pending.ownerCanceled || ctx.Err() != nil
			pending.ownerCanceled = ownerCanceled
			if err == nil && lease != nil && p.testPendingTransition != nil {
				p.testPendingTransition("publishing", lease)
			}
			if p.closed || pending.invalidated || p.serverGeneration[serverID] != generation {
				pending.invalidated = true
				pending.err = ErrUnavailable
			} else if err == nil && lease != nil {
				if ownerCanceled && pending.waiters == 0 {
					pending.err = ErrUnavailable
				} else {
					pending.lease = lease
					p.leases[lease.token] = lease
					p.leaseByKey[key] = lease
				}
			}
			close(pending.ready)
			p.mu.Unlock()

			if pending.lease == nil {
				if lease != nil {
					if p.testPendingTransition != nil {
						p.testPendingTransition("cleanup", lease)
					}
					lease.shutdown(true)
				}
				return
			}
			if p.testPendingTransition != nil {
				p.testPendingTransition("published", pending.lease)
			}
			if ownerCanceled {
				p.releasePendingOwner(pending)
				return
			}
			lease.arm(p)
		}()

		if ctx.Err() != nil {
			p.releasePendingOwner(pending)
			return nil, ErrUnavailable
		}
		if pending.err != nil {
			return nil, pending.err
		}
		if pending.lease == nil {
			return nil, ErrUnavailable
		}
		return pending.lease, nil
	}
}

// connectLease performs the slow part of acquire with p.mu released.
func (p *Pool) connectLease(ctx context.Context, key leaseKey, server Server) (*lease, error) {
	runtime, hash, err := server.executionConfig()
	if err != nil {
		return nil, err
	}
	if hash != server.ConfigHash {
		return nil, ErrChanged
	}
	ctx, cancel := context.WithTimeout(ctx, server.Timeout())
	defer cancel()
	conn, err := server.connectForCall(ctx, runtime, key.root)
	if err != nil {
		return nil, err
	}
	return &lease{
		token: randomToken(), server: key.server, root: key.root, session: key.session,
		configHash: hash, fromCallRoot: server.usesCallRoot(runtime), conn: conn, pool: p, refs: 1,
	}, nil
}

// ownedLease lets a host that hides _meta recover a lease without dispatch.
func (p *Pool) ownedLease(serverID, path, session string) string {
	root := canonicalPath(path)
	var callRoot string
	if localAbsoluteRoot(path) {
		callRoot, _ = resolveExistingRoot(path)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range p.leases {
		leaseRoot := root
		if l.fromCallRoot {
			leaseRoot = callRoot
		}
		if l.server != serverID || l.root != leaseRoot || l.session != session {
			continue
		}
		l.mu.Lock()
		active := !l.released && l.conn != nil && l.conn.Alive()
		l.mu.Unlock()
		if active {
			return l.token
		}
	}
	return ""
}

func (p *Pool) getLease(token, serverID, root, session string) (*lease, error) {
	p.mu.Lock()
	l, ok := p.leases[token]
	p.mu.Unlock()
	if !ok {
		return nil, ErrLease
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released || l.server != serverID || l.root != root || l.session != session || !l.conn.Alive() {
		return nil, ErrLease
	}
	l.refs++
	l.adopted = true
	return l, nil
}

func (p *Pool) discardBrokenLease(l *lease) {
	if l == nil {
		return
	}
	p.mu.Lock()
	current, present := p.leases[l.token]
	if present && current == l {
		p.removeLeaseLocked(l.token)
		l.mu.Lock()
		l.released = true
		l.pool = p
		l.mu.Unlock()
		p.retiring[l] = struct{}{}
	}
	p.mu.Unlock()
	if present && current == l {
		l.shutdown(true)
	}
}

func (p *Pool) Release(token string) error {
	p.mu.Lock()
	l, ok := p.leases[token]
	if ok {
		p.removeLeaseLocked(token)
		// Mark the lease released while still holding p.mu, before the token stops
		// resolving. Release used to delete first and set the flag afterwards, which
		// left a window where a concurrent Call saw released==false on a lease the
		// pool no longer held: it published a token that getLease would immediately
		// reject with lease_not_available. Setting the flag here makes "removed from
		// the pool" and "not publishable" the same instant.
		l.mu.Lock()
		l.released = true
		l.pool = p
		l.mu.Unlock()
		p.retiring[l] = struct{}{}
	}
	p.mu.Unlock()
	if !ok {
		return ErrLease
	}
	l.shutdown(false)
	return nil
}

// StaleGrant reports a schema mismatch requiring an explicit operator re-grant.
