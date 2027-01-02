package gateway

import (
	"context"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"recalldock.local/recalldock/internal/opsstore"
)

type Pool struct {
	RegistryPath  string
	Ops           *opsstore.Store
	IdleTTL       time.Duration
	Host          string // trusted launcher configuration, never a model argument
	HostSessionID string
	Trust         string // "agent" (local host delegate) or "strict" (exact grants)
	ServerVersion string // reported in MCP initialize serverInfo.version; defaults to "1"
	// CurrentSnapshotSlotKey optionally returns the active sidecar observer's
	// deterministic_snapshot slot key (e.g. "session:<host>:<session_id>").
	// When non-nil, MCP work_read excludes this slot so a running session never
	// shadows the prior session's rescue snapshot.
	CurrentSnapshotSlotKey func() string
	// maxLeases overrides maxConcurrentLeases when positive. It is unexported on
	// purpose: the bound is a fixed production constant, and an exported field
	// would let any caller (or a future config parser) raise or lift it. Only
	// tests in this package can lower it, and only to reach the boundary with a
	// few synthetic leases instead of 512 real backend processes.
	maxLeases int
	// testPendingTransition provides deterministic gates around pending publication.
	testPendingTransition func(string, *lease)
	mu                    sync.Mutex
	leases                map[string]*lease
	leaseByKey            map[leaseKey]*lease
	retiring              map[*lease]struct{}
	// closed is set by Close. It exists because connecting happens outside p.mu
	// (see acquire): without it, a connect that finishes after Close would insert
	// its lease into a pool nobody owns, so the backend process would leak with no
	// way to release it. Acquire refuses once closed, and the connect completion
	// path checks the flag before publishing.
	closed bool
	// pending holds in-flight connection attempts keyed by leaseKey. It exists
	// so connecting happens outside p.mu (see acquire) without letting two
	// callers race into duplicate backends for the same server/root/session.
	// Each entry is closed when its attempt finishes, success or failure.
	//
	// A pending entry also reserves a lease slot: every pending attempt will own
	// one backend if it succeeds, so capacity is counted as
	// len(leases)+len(pending). Counting only len(leases) let several concurrent
	// connects pass the bound check and then all succeed, overshooting
	// maxConcurrentLeases.
	pending          map[leaseKey]*pendingConnect
	transient        map[*transientConnect]struct{}
	serverGeneration map[string]uint64
	serverConfigHash map[string]string
	discoveryLocks   map[string]*sync.Mutex
}

// leaseKey is the identity a lease is keyed by. It is a struct rather than a
// concatenated string so that a server ID or session containing the separator
// cannot alias a different key.
type leaseKey struct {
	server, root, session string
}

// pendingConnect is one in-flight connection attempt. Callers that want the
// same key wait on ready instead of starting a second backend.
type pendingConnect struct {
	ready chan struct{}
	done  chan struct{}
	lease *lease
	err   error
	// waiters counts callers sharing this attempt. It is protected by p.mu.
	waiters       int
	ownerCanceled bool
	ownerReleased bool
	// invalidated prevents CloseServer, Remove, or Close from publishing a late
	// connection after they have revoked this attempt.
	invalidated bool
	// cancel aborts the owner's connect. Pool.Close uses it so a shutdown does not
	// have to wait out a backend's full startup timeout before returning.
	cancel context.CancelFunc
}

type transientConnect struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type lease struct {
	mu                           sync.Mutex
	token, server, root, session string
	configHash                   string
	fromCallRoot                 bool
	conn                         *connection
	pool                         *Pool
	refs                         int
	// adopted is true once any caller other than the initial pending owner has
	// claimed or reused this stateful lease (protected by mu). Once adopted,
	// pending-owner or sibling-waiter cancellation must not evict the lease.
	adopted    bool
	released   bool
	timer      *time.Timer
	timerEpoch uint64
}

type CallRequest struct {
	Server, Tool         string
	Arguments            any
	Root, Session, Lease string
	ExpectedSchemaHash   string
	Meta                 *mcp.Meta
	Notify               func(mcp.JSONRPCNotification)
}

func NewPool(registryPath string, ops *opsstore.Store) *Pool {
	return &Pool{
		RegistryPath:     registryPath,
		Ops:              ops,
		IdleTTL:          5 * time.Minute,
		Trust:            "agent",
		leases:           map[string]*lease{},
		leaseByKey:       map[leaseKey]*lease{},
		retiring:         map[*lease]struct{}{},
		pending:          map[leaseKey]*pendingConnect{},
		transient:        map[*transientConnect]struct{}{},
		serverGeneration: map[string]uint64{},
		serverConfigHash: map[string]string{},
		discoveryLocks:   map[string]*sync.Mutex{},
	}
}

// removeLeaseLocked keeps token and identity indexes in sync. The caller must
// hold p.mu.
func (p *Pool) removeLeaseLocked(token string) *lease {
	l := p.leases[token]
	if l == nil {
		return nil
	}
	delete(p.leases, token)
	key := leaseKey{server: l.server, root: l.root, session: l.session}
	if p.leaseByKey[key] == l {
		delete(p.leaseByKey, key)
	}
	return l
}

func (p *Pool) beginTransient(parent context.Context) (context.Context, *transientConnect, error) {
	ctx, cancel := context.WithCancel(parent)
	op := &transientConnect{cancel: cancel, done: make(chan struct{})}
	for {
		if parent.Err() != nil {
			cancel()
			return nil, nil, ErrUnavailable
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			cancel()
			return nil, nil, ErrUnavailable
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
			cancel()
			return nil, nil, reclaimErr
		}
		p.transient[op] = struct{}{}
		p.mu.Unlock()
		return ctx, op, nil
	}
}

func (p *Pool) endTransient(op *transientConnect) {
	p.mu.Lock()
	delete(p.transient, op)
	p.mu.Unlock()
	op.cancel()
	close(op.done)
}

func (p *Pool) finishRetiring(l *lease) {
	p.mu.Lock()
	delete(p.retiring, l)
	p.mu.Unlock()
}

func (p *Pool) releasePendingOwner(pending *pendingConnect) {
	p.mu.Lock()
	lease := pending.lease
	release := lease != nil && !pending.ownerReleased
	retire := false
	if release {
		pending.ownerReleased = true
		if pending.waiters == 0 && p.leases[lease.token] == lease {
			lease.mu.Lock()
			if !lease.adopted && lease.refs <= 1 && !lease.released {
				p.removeLeaseLocked(lease.token)
				lease.released = true
				lease.pool = p
				p.retiring[lease] = struct{}{}
				retire = true
			}
			lease.mu.Unlock()
		}
	}
	p.mu.Unlock()
	if release {
		lease.done()
		if !retire {
			lease.arm(p)
		}
	}
}

func (p *Pool) discoveryLock(serverID string) *sync.Mutex {
	p.mu.Lock()
	lock := p.discoveryLocks[serverID]
	if lock == nil {
		lock = &sync.Mutex{}
		p.discoveryLocks[serverID] = lock
	}
	p.mu.Unlock()
	return lock
}

// maxConcurrentLeases bounds live backend processes (not registered servers).
// It matches the per-server grant cap so a gateway cannot hold more child
// processes than the registry can meaningfully describe.
