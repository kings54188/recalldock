package gateway

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sort"

	"github.com/mark3labs/mcp-go/mcp"
	"recalldock.local/recalldock/internal/toolargs"
)

type StaleGrant struct {
	Server       string `json:"server"`
	Tool         string `json:"tool"`
	GrantHash    string `json:"grant_schema_hash"`
	CurrentHash  string `json:"current_schema_hash"`
	ReadOnly     bool   `json:"read_only"`
	ArgumentsSet bool   `json:"arguments_bound"`
}

func (p *Pool) StaleGrants() ([]StaleGrant, error) {
	reg, err := p.registry()
	if err != nil {
		return nil, err
	}
	stale := []StaleGrant{}
	for id, server := range reg.Servers {
		if len(server.Grants) == 0 || p.Ops == nil {
			continue
		}
		catalog, err := p.Ops.LoadCatalog(id)
		if err != nil || len(catalog) == 0 {
			continue
		}
		current := make(map[string]string, len(catalog))
		for _, record := range catalog {
			current[record.Name] = record.SchemaHash
		}
		for _, grant := range server.Grants {
			hash, ok := current[grant.Tool]
			if ok && hash == grant.SchemaHash {
				continue
			}
			stale = append(stale, StaleGrant{
				Server: id, Tool: grant.Tool, GrantHash: grant.SchemaHash,
				CurrentHash: hash, ReadOnly: grant.ReadOnly, ArgumentsSet: grant.ArgumentsHash != "",
			})
		}
	}
	sort.Slice(stale, func(i, j int) bool {
		if stale[i].Server == stale[j].Server {
			return stale[i].Tool < stale[j].Tool
		}
		return stale[i].Server < stale[j].Server
	})
	return stale, nil
}

// Call enforces operator grants against live identity: configuration changes
// and changed tool definitions invalidate old approvals instead of reusing them.
func (p *Pool) Call(ctx context.Context, req CallRequest) (result *mcp.CallToolResult, token string, err error) {
	if ctx.Err() != nil {
		return nil, "", ErrUnavailable
	}
	reg, err := p.registry()
	if err != nil {
		return nil, "", err
	}
	server, ok := reg.Servers[req.Server]
	if !ok {
		p.CloseServer(req.Server)
		return nil, "", ErrApproval
	}
	if p.Host != "" && server.Host != "" && p.Host != server.Host {
		return nil, "", ErrApproval
	}
	if !server.Enabled || !server.StartAllowed {
		p.CloseServer(req.Server)
		return nil, "", ErrApproval
	}
	if !filepath.IsAbs(req.Root) || req.Session == "" {
		return nil, "", ErrApproval
	}
	record, err := p.Ops.LoadCatalogTool(req.Server, req.Tool)
	if err != nil {
		return nil, "", errors.New("backend_not_discovered: refresh this server to cache the selected tool first")
	}
	selected := &record
	runtime, hash, err := server.executionConfig()
	if err != nil {
		return nil, "", err
	}
	if hash != selected.ConfigHash {
		p.CloseServer(req.Server)
		return nil, "", ErrChanged
	}
	if err := p.observeCallConfig(req.Server, hash); err != nil {
		return nil, "", err
	}
	if p.Trust != "agent" && server.ConfigHash != "" && hash != server.ConfigHash {
		return nil, "", ErrApproval
	}
	if p.Trust != "agent" && req.ExpectedSchemaHash != "" && req.ExpectedSchemaHash != selected.SchemaHash {
		return nil, "", ErrChanged
	}
	var root, recursiveRoot string
	if server.usesCallRoot(runtime) {
		root, err = server.approvedCWD(req.Root)
		if err != nil {
			return nil, "", err
		}
		recursiveRoot = root
	} else {
		root = canonicalPath(req.Root)
		if p.Trust != "agent" && slices.ContainsFunc(server.Grants, func(g Grant) bool {
			return g.Tool == req.Tool && g.Recursive
		}) {
			recursiveRoot, _ = resolveExistingRoot(req.Root)
		}
	}
	if p.Trust != "agent" {
		if _, ok := server.allowed(req.Tool, selected.SchemaHash, root, recursiveRoot, req.Session, req.Arguments); !ok {
			return nil, "", ErrApproval
		}
	}
	var conn *connection
	var l *lease
	callBaseCtx := ctx
	// Once a stateful connection is owned, expose its control token even if a
	// later schema check or backend call fails. An unknown outcome must never
	// force the caller to wait for TTL merely to release its own connection.
	//
	// A lease that a concurrent tools_release removed while this call was running
	// is the exception: its token no longer resolves, so publishing it would hand
	// the caller a dead handle (audit D4).
	defer func() {
		if l == nil {
			return
		}
		p.mu.Lock()
		current, present := p.leases[l.token]
		l.mu.Lock()
		conn := l.conn
		owned := present && current == l && !l.released && conn != nil && conn.Alive()
		l.mu.Unlock()
		p.mu.Unlock()
		if owned {
			token = l.token
		}
	}()
	if req.Lease != "" {
		leaseConn, err := p.getLease(req.Lease, req.Server, root, req.Session)
		if err != nil {
			return nil, "", err
		}
		l = leaseConn
		conn = leaseConn.conn
		defer func() { l.done(); l.arm(p) }()
		if l.configHash != hash {
			p.CloseServer(req.Server)
			return nil, "", ErrChanged
		}
	} else if server.Stateful {
		created, err := p.acquire(ctx, req.Server, root, req.Session, server)
		if err != nil {
			return nil, "", err
		}
		l = created
		conn = created.conn
		defer func() { l.done(); l.arm(p) }()
	} else {
		transientCtx, operation, err := p.beginTransient(ctx)
		if err != nil {
			return nil, "", err
		}
		defer p.endTransient(operation)
		callBaseCtx = transientCtx
		cctx, cancel := context.WithTimeout(transientCtx, server.Timeout())
		defer cancel()
		fresh, err := server.connectForCall(cctx, runtime, root)
		if err != nil {
			return nil, "", err
		}
		conn = fresh
		defer conn.Close()
	}
	callCtx, cancel := context.WithTimeout(callBaseCtx, server.Timeout())
	defer cancel()
	tools, err := conn.Tools(callCtx)
	if err != nil {
		if callCtx.Err() == nil {
			p.discardBrokenLease(l)
		}
		return nil, "", err
	}
	var live *mcp.Tool
	for i := range tools {
		if tools[i].Name == req.Tool {
			live = &tools[i]
			break
		}
	}
	if live == nil {
		return nil, "", ErrChanged
	}
	schemaHash := Fingerprint(*live)
	if schemaHash != selected.SchemaHash {
		return nil, "", ErrChanged
	}
	arguments, ok := req.Arguments.(map[string]any)
	if req.Arguments == nil {
		arguments, ok = map[string]any{}, true
	}
	if !ok {
		return nil, "", errors.New("invalid_arguments: expected an argument object")
	}
	// Some existing backends omit their input schema entirely. Their empty
	// schema remains pass-through; validate whenever the live schema names
	// properties or required fields.
	if len(live.InputSchema.Properties) > 0 || len(live.InputSchema.Required) > 0 {
		if err := toolargs.Validate(arguments, live.InputSchema); err != nil {
			return nil, "", errors.New("invalid_arguments: " + err.Error())
		}
	}
	if p.Trust != "agent" {
		if _, ok := server.allowed(req.Tool, schemaHash, root, recursiveRoot, req.Session, req.Arguments); !ok {
			return nil, "", ErrApproval
		}
	}
	// Arbitrary request metadata is outside the granted argument digest and may
	// affect backend routing or behavior. Forward only the MCP progress token,
	// which CallWithProgress remaps to an independent backend token.
	var meta *mcp.Meta
	if req.Meta != nil && req.Meta.ProgressToken != nil && req.Notify != nil {
		meta = &mcp.Meta{ProgressToken: req.Meta.ProgressToken}
	}
	result, err = conn.CallWithProgress(callCtx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: req.Tool, Arguments: req.Arguments, Meta: meta}}, req.Notify)
	if err != nil {
		if callCtx.Err() == nil {
			p.discardBrokenLease(l)
		}
		return nil, "", ErrUnknown
	}
	// The deferred block above publishes l.token when the lease is still owned.
	// Re-arming schedules the idle TTL; it must happen even if the lease was
	// released concurrently, because arm() is a no-op for a released lease.
	if l != nil {
		l.arm(p)
	}
	return result, token, nil
}
