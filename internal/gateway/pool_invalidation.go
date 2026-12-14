package gateway

func (p *Pool) CloseServer(serverID string) {
	p.mu.Lock()
	closing, pending := p.invalidateServerLocked(serverID)
	p.mu.Unlock()
	drainInvalidatedServer(closing, pending)
}

func (p *Pool) invalidateServerLocked(serverID string) ([]*lease, []*pendingConnect) {
	p.serverGeneration[serverID]++
	var closing []*lease
	for token, l := range p.leases {
		if l.server == serverID {
			closing = append(closing, l)
			p.removeLeaseLocked(token)
			// Same ordering rule as Release: mark released before the token stops
			// resolving, so a concurrent Call cannot publish a token that is already
			// gone from the pool.
			l.mu.Lock()
			l.released = true
			l.pool = p
			l.mu.Unlock()
			p.retiring[l] = struct{}{}
		}
	}
	var pending []*pendingConnect
	for key, pc := range p.pending {
		if key.server == serverID {
			pc.invalidated = true
			pending = append(pending, pc)
		}
	}
	return closing, pending
}

func drainInvalidatedServer(closing []*lease, pending []*pendingConnect) {
	for _, pc := range pending {
		if pc.cancel != nil {
			pc.cancel()
		}
	}
	for _, l := range closing {
		// Server removal and configuration drift retire the lease without
		// interrupting tool calls that already hold a reference.
		l.shutdown(false)
	}
	for _, pc := range pending {
		<-pc.done
	}
}
