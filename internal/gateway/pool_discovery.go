package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"recalldock.local/recalldock/internal/opsstore"
)

func backendCWD(runtime Runtime) string {
	if runtime.CWD != "" {
		return runtime.CWD
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return cwd
}

func (s Server) usesCallRoot(rt Runtime) bool {
	return rt.Type == "stdio" && rt.CWD == "" && len(s.CWDFromRoots) != 0
}

func (s Server) approvedCWD(path string) (string, error) {
	invalid := errors.New("backend cwd root must be an existing local directory")
	if !localAbsoluteRoot(path) {
		return "", invalid
	}
	root, err := resolveExistingRoot(path)
	if err != nil || !localAbsoluteRoot(root) {
		return "", invalid
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return "", invalid
	}
	// Compare against the operator's stored paths. Resolving those paths again
	// could let a symlink replacement authorize a different directory.
	if !slices.ContainsFunc(s.CWDFromRoots, func(dir string) bool { return cleanRootPath(dir) == root }) {
		return "", fmt.Errorf("%w: tool root is outside the backend's cwd_from_roots", ErrApproval)
	}
	return root, nil
}

func (s Server) connectForCall(ctx context.Context, rt Runtime, root string) (*connection, error) {
	if !s.usesCallRoot(rt) {
		return connect(ctx, rt, backendCWD(rt))
	}
	// Recheck the canonical root at launch, after any wait to acquire a lease.
	cwd, err := s.approvedCWD(root)
	if err != nil {
		return nil, err
	}
	if cwd != root {
		return nil, ErrApproval
	}
	return connect(ctx, rt, cwd)
}

func (p *Pool) discoverWith(ctx context.Context, serverID string) (Server, Runtime, string, *connection, []opsstore.ToolRecord, error) {
	reg, err := p.registry()
	if err != nil {
		return Server{}, Runtime{}, "", nil, nil, err
	}
	server, ok := reg.Servers[serverID]
	if !ok {
		return Server{}, Runtime{}, "", nil, nil, fmt.Errorf("unknown backend %q", serverID)
	}
	if p.Host != "" && server.Host != "" && p.Host != server.Host {
		return Server{}, Runtime{}, "", nil, nil, ErrApproval
	}
	if !server.Enabled || !server.StartAllowed {
		return Server{}, Runtime{}, "", nil, nil, ErrApproval
	}
	runtime, hash, err := server.executionConfig()
	if err != nil {
		return Server{}, Runtime{}, "", nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, server.Timeout())
	defer cancel()
	conn, err := connect(ctx, runtime, backendCWD(runtime))
	if err != nil {
		return Server{}, Runtime{}, "", nil, nil, err
	}
	tools, err := conn.Tools(ctx)
	if err != nil {
		conn.Close()
		return Server{}, Runtime{}, "", nil, nil, err
	}
	records := make([]opsstore.ToolRecord, 0, len(tools))
	for _, tool := range tools {
		schema, err := json.Marshal(tool)
		if err != nil {
			conn.Close()
			return Server{}, Runtime{}, "", nil, nil, errors.New("tool definition is not encodable")
		}
		records = append(records, opsstore.ToolRecord{Server: serverID, Name: tool.Name, ConfigHash: hash, SchemaHash: Fingerprint(tool), Summary: clipText(tool.Description, 300), SchemaJSON: string(schema)})
	}
	return server, runtime, hash, conn, records, nil
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && (s[n]&0xc0) == 0x80 {
		n--
	}
	return s[:n] + "…"
}

// Discover connects once to an operator-approved backend, caches bounded tool
// metadata and closes the connection. Discovery never starts all servers.
func (p *Pool) Discover(serverID string) (Server, []opsstore.ToolRecord, error) {
	lock := p.discoveryLock(serverID)
	lock.Lock()
	defer lock.Unlock()

	ctx, operation, err := p.beginTransient(context.Background())
	if err != nil {
		return Server{}, nil, err
	}
	defer p.endTransient(operation)

	server, _, hash, conn, records, err := p.discoverWith(ctx, serverID)
	if err != nil {
		return server, nil, err
	}
	defer conn.Close()
	if ctx.Err() != nil {
		return server, nil, ErrUnavailable
	}
	if _, currentHash, err := server.executionConfig(); err != nil || currentHash != hash {
		return server, nil, ErrChanged
	}
	previous, err := p.Ops.LoadCatalog(serverID)
	if err != nil {
		return server, nil, err
	}
	if err := p.Ops.SaveCatalog(serverID, hash, records); err != nil {
		return server, nil, err
	}
	// Keep the registry identity aligned with the catalog this discovery just
	// created. Without it a successful discover could still leave Call with a
	// stale config_hash and reject every agent-mode call.
	changed := false
	if err := p.Update(func(reg *Registry) error {
		current, ok := reg.Servers[serverID]
		if !ok {
			return ErrUnavailable
		}
		if !slices.Equal(current.CWDFromRoots, server.CWDFromRoots) {
			return ErrChanged
		}
		if current.ConfigHash != hash {
			changed = true
			current.ConfigHash = hash
			current.Grants = nil
		}
		reg.Servers[serverID] = current
		return nil
	}); err != nil {
		var rollbackErr error
		if len(previous) == 0 {
			rollbackErr = p.Ops.RemoveServerCatalog(serverID)
		} else {
			rollbackErr = p.Ops.SaveCatalog(serverID, previous[0].ConfigHash, previous)
		}
		if rollbackErr != nil {
			return server, nil, errors.Join(err, fmt.Errorf("restore previous catalog: %w", rollbackErr))
		}
		return server, nil, err
	}
	p.rememberDiscovery(serverID, hash, changed)
	return server, records, nil
}

func (p *Pool) rememberDiscovery(serverID, hash string, changed bool) {
	p.mu.Lock()
	previous, tracked := p.serverConfigHash[serverID]
	p.serverConfigHash[serverID] = hash
	var closing []*lease
	var pending []*pendingConnect
	if changed || tracked && previous != hash {
		closing, pending = p.invalidateServerLocked(serverID)
	}
	p.mu.Unlock()
	drainInvalidatedServer(closing, pending)
}

// A separate gateway discover command can refresh the shared registry and
// catalog. Check the current registry before replacing an observed identity so
// a call holding a stale snapshot cannot retire the newer connections.
func (p *Pool) observeCallConfig(serverID, hash string) error {
	p.mu.Lock()
	previous, tracked := p.serverConfigHash[serverID]
	if !tracked {
		p.serverConfigHash[serverID] = hash
	}
	p.mu.Unlock()
	if !tracked || previous == hash {
		return nil
	}
	lock := p.discoveryLock(serverID)
	lock.Lock()
	defer lock.Unlock()
	reg, err := p.registry()
	if err != nil {
		return err
	}
	if reg.Servers[serverID].ConfigHash != hash {
		return ErrChanged
	}
	p.rememberDiscovery(serverID, hash, false)
	return nil
}
