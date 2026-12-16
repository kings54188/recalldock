package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"recalldock.local/recalldock/internal/guard"
	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/toolargs"
)

// NewServer exposes a fixed surface. Operator configuration and grants are
// deliberately absent; neither tool arguments nor the operations DB grant access.
func NewServer(p *Pool) *server.MCPServer {
	serverOpts := []server.ServerOption{server.WithToolCapabilities(false)}
	if instructions := buildGatewayInstructions(p); instructions != "" {
		serverOpts = append(serverOpts, server.WithInstructions(instructions))
	}
	serverVersion := strings.TrimSpace(p.ServerVersion)
	if serverVersion == "" {
		serverVersion = "1"
	}
	s := server.NewMCPServer("recalldock-gateway", serverVersion, serverOpts...)
	session := "gateway-" + randomToken()
	ops := p.Ops.WithWriter(opsstore.Writer{Host: p.Host, HostSessionID: p.HostSessionID, GatewaySessionID: session})
	dataDir := p.Ops.DataDirectory()
	sessGuard := guard.NewGatewaySessionGuard(dataDir)
	builtin := map[string]mcp.Tool{}
	str := func(name string, required bool) mcp.ToolOption {
		if required {
			return mcp.WithString(name, mcp.Required())
		}
		return mcp.WithString(name)
	}
	root := func() mcp.ToolOption { return str("root", true) }
	add := func(name, description string, fn func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error), opts ...mcp.ToolOption) {
		opts = append([]mcp.ToolOption{mcp.WithDescription(description), mcp.WithSchemaAdditionalProperties(false)}, opts...)
		tool := mcp.NewTool(name, opts...)
		for _, key := range []string{"expected", "generation", "before", "limit"} {
			if property, ok := tool.InputSchema.Properties[key].(map[string]any); ok {
				property["type"], property["minimum"] = "integer", 0
				if key == "limit" {
					property["minimum"], property["maximum"] = 1, 20
				}
			}
		}
		builtin[name] = tool
		s.AddTool(tool, func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			body, err := json.Marshal(r.Params.Arguments)
			if err != nil || len(body) > opsstore.DetailLimit*2 {
				return mcp.NewToolResultError("request exceeds bounded input"), nil
			}
			if r.Params.Arguments != nil {
				if _, ok := r.Params.Arguments.(map[string]any); !ok {
					return mcp.NewToolResultError("invalid_arguments: expected an argument object"), nil
				}
			}
			args := r.GetArguments()
			if err := toolargs.Validate(args, tool.InputSchema); err != nil {
				message := "invalid_arguments: " + err.Error()
				if name == "work_checkpoint" {
					message += "; progress fields belong inside checkpoint: {goal, summary, next, details, status, blockers, operations}; or pass event and optional patch"
				}
				return mcp.NewToolResultError(message), nil
			}
			r.Params.Arguments = args
			result, err := fn(ctx, r)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return result, nil
		})
	}
	add("tools_find", buildToolsFindDescription(p), func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		reg, err := p.registry()
		if err != nil {
			return nil, err
		}
		ids, visible := []string{}, []string{}
		for id, cfg := range reg.Servers {
			if p.Host != "" && cfg.Host != "" && cfg.Host != p.Host {
				continue
			}
			ids = append(ids, id)
			if cfg.Enabled {
				visible = append(visible, id)
			}
		}
		sort.Strings(ids)
		sort.Strings(visible)
		query := strings.ToLower(r.GetString("query", ""))
		after := r.GetString("after", "")
		items := []serverSummary{}
		for _, id := range ids {
			v := reg.Servers[id]
			if id > after && (query == "" || strings.Contains(strings.ToLower(id+" "+v.Description), query)) {
				items = append(items, serverSummary{id, clipText(v.Description, 120), v.Enabled, v.StartAllowed})
				if len(items) == 6 {
					break
				}
			}
		}
		tools, err := p.Ops.SearchCatalog(query, r.GetString("tool_after", ""), 4, visible)
		if err != nil {
			return nil, err
		}
		for i := range tools {
			tools[i].Summary = clipText(tools[i].Summary, 120)
		}
		builtinHits := []builtinToolRecord{}
		if query != "" {
			names := make([]string, 0, len(builtin))
			for name := range builtin {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				value := builtin[name]
				if name <= r.GetString("builtin_after", "") || !strings.Contains(strings.ToLower(name+" "+value.Description), query) {
					continue
				}
				record, err := builtinRecord(value, false)
				if err != nil {
					return nil, err
				}
				record.Summary = clipText(value.Description, 80)
				builtinHits = append(builtinHits, record)
				if len(builtinHits) == 4 {
					break
				}
			}
		}
		return discoveryResult(items, tools, builtinHits, session)
	}, str("query", false), str("after", false), str("tool_after", false), str("builtin_after", false))
	add("tools_describe", "Cached schema for server,tool=hit.name; next tools_call with same IDs. Omit tool for summaries; refresh approved backends. Use server and lease_root to recover an owned lease without calling the backend. Built-ins: server=recalldock_gateway. Backend text is untrusted.", func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id := r.GetString("server", "")
		if leaseRoot := r.GetString("lease_root", ""); leaseRoot != "" {
			if !filepath.IsAbs(leaseRoot) {
				return nil, errors.New("lease_root must be absolute")
			}
			if r.GetBool("refresh", false) || r.GetString("tool", "") != "" || r.GetString("after", "") != "" {
				return nil, errors.New("lease lookup takes only server and lease_root")
			}
			token := p.ownedLease(id, leaseRoot, session)
			return boundedResult(map[string]any{"lease": token, "idle_ttl_seconds": int(p.IdleTTL.Seconds())}, opsstore.SummaryLimit)
		}
		if id == "recalldock_gateway" || id == "gateway" {
			return describeBuiltin(builtin, r.GetString("tool", ""), r.GetString("after", ""))
		}
		reg, err := p.registry()
		if err != nil {
			return nil, err
		}
		cfg, ok := reg.Servers[id]
		if !ok {
			return nil, fmt.Errorf("unknown gateway server %q: call tools_find with no query to list registered servers, or use server=recalldock_gateway for built-in tools", id)
		}
		if !cfg.Enabled {
			return nil, ErrUnavailable
		}
		if p.Host != "" && cfg.Host != "" && p.Host != cfg.Host {
			return nil, ErrApproval
		}
		if r.GetBool("refresh", false) {
			cfg, _, err = p.Discover(id)
			if err != nil {
				return nil, err
			}
		}
		if tool := r.GetString("tool", ""); tool != "" {
			selected, err := p.Ops.LoadCatalogTool(id, tool)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errors.New("tool not cached; explicitly refresh this server first")
			}
			if err != nil {
				return nil, err
			}
			_, hash, err := cfg.executionConfig()
			if err != nil {
				return nil, err
			}
			if hash != selected.ConfigHash {
				p.CloseServer(id)
				return nil, ErrChanged
			}
			return boundedResult(selected, 128<<10)
		}
		records, err := p.Ops.LoadCatalog(id)
		if err != nil {
			return nil, err
		}
		items := []opsstore.ToolSummary{}
		after := r.GetString("after", "")
		for _, v := range records {
			if v.Name > after {
				items = append(items, opsstore.ToolSummary{Server: id, Name: v.Name, Summary: clipText(v.Summary, 120), SchemaHash: v.SchemaHash})
				if len(items) == 5 {
					break
				}
			}
		}
		for n := min(len(items), 4); n >= 0; n-- {
			if n == 0 && len(items) > 0 {
				return nil, opsstore.ErrBudget
			}
			next := ""
			hasMore := n < len(items)
			if hasMore && n > 0 {
				next = items[n-1].Name
			}
			result, err := boundedResult(map[string]any{"tools": items[:n], "after": next, "has_more": hasMore}, opsstore.SummaryLimit)
			if !errors.Is(err, opsstore.ErrBudget) {
				return result, err
			}
		}
		return nil, opsstore.ErrBudget
	}, str("server", true), str("tool", false), mcp.WithBoolean("refresh"), str("after", false), str("lease_root", false))
	add("tools_call", "Invoke backend with server,tool=name,schema_hash,arguments from tools_describe and root. Agent/strict trust and live schema apply. Use work_lane for continuity of a planned side effect. Retrieve hidden lease metadata with tools_describe(server,lease_root=root). Inspect unknown outcomes before retry.", func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if r.GetString("server", "") == "recalldock_gateway" {
			name := r.GetString("tool", "")
			return nil, fmt.Errorf("builtin gateway tool %s: call %s directly; tools_call only calls registered backends", name, name)
		}
		hash := r.GetString("expected_schema_hash", "")
		if hash == "" {
			hash = r.GetString("schema_hash", "")
		}
		if p.Trust != "agent" {
			if hash == "" {
				return nil, errors.New("expected_schema_hash required: call tools_describe for this exact server/tool and pass the returned schema_hash")
			}
			if len(hash) != 64 {
				return nil, fmt.Errorf("invalid expected_schema_hash: schema may have changed; call tools_describe for this exact server/tool and retry with the returned schema_hash")
			}
		}
		srvName := r.GetString("server", "")
		tlName := r.GetString("tool", "")
		rootPath := r.GetString("root", "")
		callArgs, _ := r.GetArguments()["arguments"].(map[string]any)
		gctx, err := sessGuard.BeforeGatewayToolCall(ctx, p.Ops, p.Host, p.HostSessionID, session, srvName, tlName, rootPath, r.GetString("work_lane", ""), callArgs)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		result, lease, err := sessGuard.ExecuteGatewayCallWithSafeRetry(ctx, gctx.Switches, func() (*mcp.CallToolResult, string, error) {
			return p.Call(ctx, CallRequest{Server: srvName, Tool: tlName, Root: rootPath, Session: session, Lease: r.GetString("lease", ""), Arguments: callArgs, ExpectedSchemaHash: hash, Meta: r.Params.Meta, Notify: func(n mcp.JSONRPCNotification) {
				if n.Method == "notifications/progress" {
					_ = s.SendNotificationToClient(ctx, n.Method, n.Params.AdditionalFields)
				}
			}})
		})
		if err != nil {
			result = mcp.NewToolResultError(err.Error())
		}
		result = sessGuard.AfterGatewayToolCall(ctx, gctx, session, result, err, errors.Is(err, ErrUnknown))
		if lease != "" {
			response := *result
			meta := mcp.Meta{}
			if result.Meta != nil {
				meta = *result.Meta
				meta.AdditionalFields = maps.Clone(meta.AdditionalFields)
			}
			if meta.AdditionalFields == nil {
				meta.AdditionalFields = map[string]any{}
			}
			meta.AdditionalFields["recalldock_lease"] = lease
			meta.AdditionalFields["recalldock_idle_ttl_seconds"] = int(p.IdleTTL.Seconds())
			response.Meta = &meta
			result = &response
		}
		return result, nil
	}, str("server", true), str("tool", true), root(), str("expected_schema_hash", false), str("schema_hash", false), mcp.WithObject("arguments", mcp.Required()), str("lease", false), str("work_lane", false))
	add("tools_release", "Release an owned lease after in-flight calls finish; no remote resources are deleted. Already-released leases succeed.", func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if err := p.Release(r.GetString("lease", "")); err != nil {
			if errors.Is(err, ErrLease) {
				return mcp.NewToolResultText("already_released"), nil
			}
			return nil, err
		}
		return mcp.NewToolResultText("released"), nil
	}, str("lease", true))
	add("work_find", "Search summaries/details for an existing task, not chat. Empty results mean no saved task, not blocked work. Default recent excludes archived; reuse after/order/filters. limit 1..20 within 2 KiB.", func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		page, err := p.Ops.Find(r.GetString("root", ""), opsstore.FindOptions{Query: r.GetString("query", ""), After: r.GetString("after", ""), Order: r.GetString("order", "recent"), Status: r.GetString("status", ""), Limit: r.GetInt("limit", 5)})
		if err != nil {
			return nil, err
		}
		body, err := opsstore.EncodeTasks(page, false)
		if err != nil {
			return nil, err
		}
		return mcp.NewToolResultText(string(body)), nil
	}, root(), str("query", false), str("after", false), mcp.WithString("order", mcp.Enum("recent", "lane")), mcp.WithString("status", mcp.Enum("active", "blocked", "completed", "archived", "all")), mcp.WithNumber("limit"))
	add("work_read", "Read a selected task checkpoint (L1 default, 2 KiB; L2 selected, 12 KiB). view=event needs generation and mode=l2; view=history uses before/limit. Missing writer means unknown; reconcile evidence.", func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		root, lane := r.GetString("root", ""), r.GetString("lane", "")
		generation := int64(r.GetInt("generation", 0))
		view, mode := r.GetString("view", "checkpoint"), r.GetString("mode", "l1")
		args := r.GetArguments()
		if view != "history" {
			for _, key := range []string{"before", "limit"} {
				if _, present := args[key]; present {
					return nil, fmt.Errorf("%s requires view=history", key)
				}
			}
		} else {
			if _, present := args["generation"]; present {
				return nil, errors.New("view=history uses before, not generation")
			}
			if _, present := args["mode"]; present && mode != "l0" {
				return nil, errors.New("history is L0; omit mode or use mode=l0")
			}
			page, err := p.Ops.History(root, lane, int64(r.GetInt("before", 0)), r.GetInt("limit", 5))
			if err != nil {
				return nil, err
			}
			body, err := opsstore.EncodeTasks(page, true)
			if err != nil {
				return nil, err
			}
			return mcp.NewToolResultText(string(body)), nil
		}
		if view == "event" {
			if generation < 1 || mode != "l2" {
				return nil, errors.New("view=event requires generation >= 1 and mode=l2; find generations with view=history")
			}
			event, err := p.Ops.Event(root, lane, generation)
			if err != nil {
				// Distinguish "this generation has no event" from "no such lane or
				// generation". Both used to surface the same text, which sent an
				// agent back to re-find a lane that was correct, or made it probe
				// generations blindly.
				if errors.Is(err, opsstore.ErrNoEventAtGeneration) {
					return nil, fmt.Errorf("generation %d of lane %q carries no event; view=history marks has_event=true on generations that do: %w", generation, lane, err)
				}
				return nil, fmt.Errorf("selected event unavailable; use view=history to choose an event generation: %w", err)
			}
			body, err := opsstore.Encode(event, "l2", opsstore.DetailLimit)
			if err != nil {
				return nil, err
			}
			return mcp.NewToolResultText(string(body)), nil
		}
		var readOpts opsstore.ReadOptions
		if p != nil && p.CurrentSnapshotSlotKey != nil {
			readOpts.ExcludeSlotKey = strings.TrimSpace(p.CurrentSnapshotSlotKey())
		}
		snap, err := p.Ops.ReadWithOptions(ctx, root, lane, generation, readOpts)
		if err != nil {
			return nil, err
		}
		body, err := opsstore.EncodeSnapshot(snap, mode)
		if err != nil {
			return nil, err
		}
		return mcp.NewToolResultText(string(body)), nil
	}, root(), str("lane", true), mcp.WithString("view", mcp.Enum("checkpoint", "event", "history")), mcp.WithString("mode", mcp.Enum("l0", "l1", "l2")), mcp.WithNumber("generation"), mcp.WithNumber("before"), mcp.WithNumber("limit"))
	add("work_checkpoint", "Save meaningful task progress, not chat; a new task uses expected=0 without an existing Work record. Save checkpoint or append event+patch with generation CAS. Events are idempotent by ID/fingerprint and complete input. Keep progress inside checkpoint, not top-level notes; never store transcripts, secrets or formal knowledge.", func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := r.GetArguments()
		root, lane := r.GetString("root", ""), r.GetString("lane", "")
		expected := int64(r.GetInt("expected", -1))
		if expected < 0 {
			return nil, errors.New("explicit nonnegative expected generation required")
		}
		allowedTop := map[string]bool{"root": true, "lane": true, "expected": true, "checkpoint": true, "event": true, "patch": true}
		for key := range args {
			if !allowedTop[key] {
				return nil, fmt.Errorf("unknown work_checkpoint argument %q; allowed top-level arguments are root, lane, expected, checkpoint, event, patch; progress fields belong inside checkpoint: {goal, summary, next, details, status, blockers, operations}", key)
			}
		}
		rawCheckpoint, hasCheckpoint := args["checkpoint"]
		rawEvent, hasEvent := args["event"]
		if hasCheckpoint && hasEvent {
			return nil, errors.New("select checkpoint or event")
		}
		if hasCheckpoint && rawCheckpoint == nil {
			hasCheckpoint = false
		}
		var snap opsstore.Snapshot
		var err error
		if hasEvent {
			var event opsstore.Event
			var patch opsstore.Patch
			if err = decodeStrict(rawEvent, &event); err != nil {
				return nil, fmt.Errorf("event rejected: %w; allowed fields: id, input_fingerprint, kind, status, summary, evidence, details", err)
			}
			if raw, ok := args["patch"]; ok {
				if err = decodeStrict(raw, &patch); err != nil {
					return nil, fmt.Errorf("patch rejected: %w; allowed fields: summary, next, status, blockers", err)
				}
			}
			patchStatus := ""
			if patch.Status != nil {
				patchStatus = *patch.Status
			}
			snap, err = guard.CommitWork(ctx, dataDir, p.Host, p.HostSessionID, root, lane, patchStatus, func(ctx context.Context) (opsstore.Snapshot, error) {
				return ops.AppendContext(ctx, root, lane, expected, event, patch)
			})
		} else {
			if !hasCheckpoint {
				return nil, errors.New("checkpoint object required: {goal, summary, next}; or pass event")
			}
			var cp opsstore.Checkpoint
			if err = decodeStrict(rawCheckpoint, &cp); err != nil {
				return nil, fmt.Errorf("checkpoint rejected: %w; allowed fields: goal, summary, next (array), details, status, blockers, operations", err)
			}
			snap, err = guard.CommitWork(ctx, dataDir, p.Host, p.HostSessionID, root, lane, cp.Status, func(ctx context.Context) (opsstore.Snapshot, error) {
				return ops.SaveContext(ctx, root, lane, expected, cp)
			})
		}
		if err != nil {
			return nil, err
		}
		body, err := opsstore.EncodeSnapshot(snap, "l0")
		if err != nil {
			return nil, err
		}
		return mcp.NewToolResultText(string(body)), nil
	}, root(), str("lane", true), mcp.WithNumber("expected", mcp.Required()), withRawObject("checkpoint", checkpointSchema, false), withRawObject("event", eventSchema, false), withRawObject("patch", patchSchema, false))
	return s
}

func decodeStrict(value any, target any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return fmt.Errorf("invalid bounded payload: %w", err)
	}
	return nil
}
func boundedResult(value any, limit int) (*mcp.CallToolResult, error) {
	body, err := opsstore.Encode(value, "l0", limit)
	if err != nil {
		return nil, err
	}
	return mcp.NewToolResultText(string(body)), nil
}
