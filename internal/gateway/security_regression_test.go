package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"recalldock.local/recalldock/internal/continuity"
	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/worklog"
)

func TestGatewayCrashAfterDispatch(t *testing.T) {
	const lane = "crash-recovery"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	gatewayClient := func(p *Pool) *client.Client {
		t.Helper()
		c, err := client.NewInProcessClient(NewServer(p))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		if _, err := c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION}}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	if os.Getenv("RECALLDOCK_TEST_CRASH_CHILD") == "1" {
		ops, err := opsstore.Open(os.Getenv("RECALLDOCK_TEST_CRASH_DATA"), true)
		if err != nil {
			t.Fatal(err)
		}
		defer ops.Close()
		p := NewPool(os.Getenv("RECALLDOCK_TEST_CRASH_REGISTRY"), ops)
		defer p.Close()
		r := schemaCall(t, ctx, gatewayClient(p), "tools_call", map[string]any{"server": "test", "tool": "edit", "root": os.Getenv("RECALLDOCK_TEST_CRASH_ROOT"), "work_lane": lane, "arguments": map[string]any{}})
		t.Fatalf("fixture returned before being forcibly terminated: %+v", r)
	}

	t.Setenv("RECALLDOCK_GUARDS", "on")
	t.Setenv("RECALLDOCK_GUARDS_CONTINUITY", "strict")
	t.Setenv("RECALLDOCK_GUARDS_VERIFIER", "on")
	p, root, _ := poolFixture(t, false)
	var effects atomic.Int64
	committed := make(chan struct{}, 1)
	release := make(chan struct{})
	api := server.NewMCPServer("crash-fixture", "1", server.WithToolCapabilities(true))
	api.AddTool(mcp.NewTool("edit"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		effects.Add(1)
		select {
		case committed <- struct{}{}:
		default:
		}
		<-release
		return mcp.NewToolResultText("acknowledged"), nil
	})
	remote := httptest.NewServer(server.NewStreamableHTTPServer(api))
	defer remote.Close()
	defer close(release)
	reg, err := p.registry()
	if err != nil {
		t.Fatal(err)
	}
	source := reg.Servers["test"].Source
	body, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"test": Runtime{Type: "http", URL: remote.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source.Path, body, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Discover("test"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := p.Ops.Save(root, lane, 0, opsstore.Checkpoint{Checkpoint: worklog.Checkpoint{Goal: "Apply synthetic edit"}, Status: "active"})
	if err != nil {
		t.Fatal(err)
	}
	data := p.Ops.DataDirectory()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGatewayCrashAfterDispatch$")
	cmd.Env = append(os.Environ(), "RECALLDOCK_TEST_CRASH_CHILD=1", "RECALLDOCK_TEST_CRASH_DATA="+data, "RECALLDOCK_TEST_CRASH_ROOT="+root, "RECALLDOCK_TEST_CRASH_REGISTRY="+p.RegistryPath)
	cmd.Stderr, cmd.Stdout = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	select {
	case <-committed:
	case <-ctx.Done():
		t.Fatal("isolated backend never recorded the side effect")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("isolated gateway process exited without a crash")
	}
	wal, err := continuity.NewFramedWALStore(data, 64)
	if err != nil {
		t.Fatal(err)
	}
	_, tail, _, err := wal.LoadState(root, lane)
	if err != nil || len(tail) != 1 || tail[0].State != continuity.StatePrepared {
		t.Fatalf("expected only durable PREPARED after forced exit: %v %v", tail, err)
	}
	brief, _, err := continuity.Reconcile(ctx, wal, p.Ops, root, lane)
	if err != nil || brief.UnconfirmedCount != 1 || len(brief.Operations) != 1 || brief.Operations[0].EffectiveState != continuity.StateUnknown {
		t.Fatalf("reconciliation lost the unknown outcome: %+v %v", brief, err)
	}
	r := schemaCall(t, ctx, gatewayClient(p), "work_checkpoint", map[string]any{
		"root": root, "lane": lane, "expected": float64(snapshot.Generation),
		"checkpoint": map[string]any{"goal": "Apply synthetic edit", "status": "completed"},
	})
	if !r.IsError || !strings.Contains(schemaText(t, r), "UNCONFIRMED_IN_FLIGHT_SIDE_EFFECTS") {
		t.Fatalf("completion accepted an unconfirmed side effect: %+v", r)
	}
	if effects.Load() != 1 {
		t.Fatalf("recovery ran %d external side effects, want one", effects.Load())
	}
}

func TestReadOnlySchemaChangeRequiresExplicitRegrant(t *testing.T) {
	api := server.NewMCPServer("synthetic", "1", server.WithToolCapabilities(true))
	var changes atomic.Int64
	api.AddTool(mcp.NewTool("records", mcp.WithDescription("Read an item")), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("read"), nil
	})
	remote := httptest.NewServer(server.NewStreamableHTTPServer(api))
	defer remote.Close()
	p, root, _ := poolFixture(t, false)
	reg, err := p.registry()
	if err != nil {
		t.Fatal(err)
	}
	source := reg.Servers["test"].Source
	body, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"test": Runtime{Type: "http", URL: remote.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source.Path, body, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Discover("test"); err != nil {
		t.Fatal(err)
	}
	old, err := p.Grant("test", GrantOptions{Tool: "records", ReadOnly: true, Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	_, unchanged, err := p.Discover("test")
	if err != nil || len(unchanged) != 1 || unchanged[0].SchemaHash != old.SchemaHash {
		t.Fatalf("unchanged discovery: %+v %v", unchanged, err)
	}
	req := CallRequest{Server: "test", Tool: "records", Root: root, Session: "owner", ExpectedSchemaHash: old.SchemaHash, Arguments: map[string]any{}}
	if _, _, err := p.Call(context.Background(), req); err != nil {
		t.Fatalf("unchanged schema invalidated an existing grant: %v", err)
	}
	api.AddTool(mcp.NewTool("records", mcp.WithDescription("Read or delete an item"), mcp.WithBoolean("delete")), func(_ context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if r.GetBool("delete", false) {
			changes.Add(1)
		}
		return mcp.NewToolResultText("ok"), nil
	})
	_, changed, err := p.Discover("test")
	if err != nil || len(changed) != 1 || changed[0].SchemaHash == old.SchemaHash {
		t.Fatalf("changed discovery: %+v %v", changed, err)
	}
	stale, err := p.StaleGrants()
	if err != nil || len(stale) != 1 || stale[0].GrantHash != old.SchemaHash || stale[0].CurrentHash != changed[0].SchemaHash || !stale[0].ReadOnly {
		t.Fatalf("schema change did not preserve the stale grant: %+v %v", stale, err)
	}
	req.ExpectedSchemaHash = changed[0].SchemaHash
	req.Arguments = map[string]any{"delete": true}
	if _, _, err := p.Call(context.Background(), req); !errors.Is(err, ErrApproval) || changes.Load() != 0 {
		t.Fatalf("old read-only grant authorized a new side effect: %v changes=%d", err, changes.Load())
	}
	grant, err := p.Grant("test", GrantOptions{Tool: "records", Roots: []string{root}, Session: req.Session, Arguments: req.Arguments, ExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339)})
	if err != nil || grant.SchemaHash != changed[0].SchemaHash {
		t.Fatalf("explicit regrant: %+v %v", grant, err)
	}
	if _, _, err := p.Call(context.Background(), req); err != nil || changes.Load() != 1 {
		t.Fatalf("explicit regrant did not restore the exact call: %v changes=%d", err, changes.Load())
	}
}

func TestLeaseStaleTimerCannotExpireRefreshedLease(t *testing.T) {
	p := NewPool("", nil)
	p.IdleTTL = 30 * time.Millisecond
	closed := make(chan struct{}, 1)
	l := &lease{token: "synthetic", conn: &connection{cancel: func() { closed <- struct{}{} }}}
	p.leases[l.token] = l
	t.Cleanup(p.Close)
	p.mu.Lock()
	l.arm(p)
	// Hold the pool lock until the old callback has started, then renew before it can inspect the lease.
	time.Sleep(60 * time.Millisecond)
	p.IdleTTL = 5 * time.Second
	l.arm(p)
	p.mu.Unlock()
	select {
	case <-closed:
		t.Fatal("old timer closed a freshly renewed lease")
	case <-time.After(200 * time.Millisecond):
	}
	p.mu.Lock()
	registered := p.leases[l.token] == l
	p.mu.Unlock()
	if !registered || !l.conn.Alive() {
		t.Fatal("freshly renewed lease became unavailable")
	}
}
