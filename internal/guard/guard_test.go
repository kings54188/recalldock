package guard_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"recalldock.local/recalldock/internal/continuity"
	"recalldock.local/recalldock/internal/guard"
	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/retry"
	"recalldock.local/recalldock/internal/worklog"
)

func TestGatewayContinuityExplicitLaneAndUnknownOutcome(t *testing.T) {
	ctx := context.Background()
	data, root := t.TempDir(), t.TempDir()
	ops, err := opsstore.Open(data, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ops.Close() })
	const lane = "paper"
	if _, err := ops.Save(root, lane, 0, opsstore.Checkpoint{Checkpoint: worklog.Checkpoint{Goal: "Revise manuscript"}, Status: "active"}); err != nil {
		t.Fatal(err)
	}
	sg := guard.NewGatewaySessionGuard(data)
	before := func(lane string) (guard.GatewayGuardContext, error) {
		return sg.BeforeGatewayToolCall(ctx, ops, "dsh", "", "gateway-test", "office", "write", root, lane, map[string]any{"text": "normal prose"})
	}
	g, err := before("")
	if err != nil {
		t.Fatal(err)
	}
	result := mcp.NewToolResultText("ok")
	sg.AfterGatewayToolCall(ctx, g, "gateway-test", result, nil, false)
	if _, err := os.Stat(filepath.Join(data, "runtime", "continuity")); !os.IsNotExist(err) {
		t.Fatalf("ordinary tool call enrolled into active Work: %v", err)
	}
	if err := guard.VerifyWorkCheckpointCompletion(ctx, data, "dsh", "", root, lane, "completed"); err != nil {
		t.Fatalf("normal document completion rejected: %v", err)
	}
	if _, err := before("missing"); err == nil {
		t.Fatal("unknown lane accepted")
	}
	g, err = before(lane)
	if err != nil {
		t.Fatal(err)
	}
	unknown := errors.New("dispatch outcome unknown")
	sg.AfterGatewayToolCall(ctx, g, "gateway-test", mcp.NewToolResultError(unknown.Error()), unknown, true)
	cs, err := continuity.NewFramedWALStore(data, 64)
	if err != nil {
		t.Fatal(err)
	}
	_, tail, _, err := cs.LoadState(root, lane)
	if err != nil || len(tail) != 2 || tail[0].State != continuity.StatePrepared || tail[1].State != continuity.StateUnknown {
		t.Fatalf("continuity outcome lost: %v %v", tail, err)
	}
	if err := guard.VerifyWorkCheckpointCompletion(ctx, data, "dsh", "", root, lane, "completed"); err == nil || !strings.Contains(err.Error(), "UNCONFIRMED_IN_FLIGHT_SIDE_EFFECTS") {
		t.Fatalf("explicit completion with unresolved dispatch: %v", err)
	}
}

func TestGatewayRetryRequiresPositivePreDispatchEvidence(t *testing.T) {
	sg := guard.NewGatewaySessionGuard(t.TempDir())
	failures := []struct {
		name string
		err  error
		want int
	}{
		{"startup", retry.ErrPreDispatchTransient, 2},
		{"post-dispatch transport text", errors.New("broken pipe"), 1},
		{"unknown", errors.New("outcome unknown"), 1},
		{"schema", errors.New("schema changed"), 1},
	}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int
			res, lease, err := sg.ExecuteGatewayCallWithSafeRetry(context.Background(), guard.RuntimeSwitches{Retry: true}, func() (*mcp.CallToolResult, string, error) {
				attempts++
				if attempts == 1 {
					return nil, "lease-kept", tc.err
				}
				return mcp.NewToolResultText("ok"), "lease-kept", nil
			})
			if attempts != tc.want || lease != "lease-kept" {
				t.Fatalf("attempts=%d lease=%q error=%v", attempts, lease, err)
			}
			if tc.want == 1 && !errors.Is(err, tc.err) || tc.want == 2 && (err != nil || res == nil) {
				t.Fatalf("unexpected retry result: %v, %v", res, err)
			}
		})
	}
}

func TestGatewayStrictInspectsFullTextAndDecodedJSON(t *testing.T) {
	t.Setenv("RECALLDOCK_GUARDS_PRIVACY", "strict")
	sg := guard.NewGatewaySessionGuard(t.TempDir())
	ctx := context.Background()
	root := t.TempDir()
	fixture := "ghp_" + strings.Repeat("Z", 36)
	escaped := "\\u0067" + fixture[1:]
	tests := map[string]*mcp.CallToolResult{
		"after old scan cap":   mcp.NewToolResultText(strings.Repeat(" ", 600<<10) + fixture),
		"escaped JSON key":     mcp.NewToolResultText(`{"outer":[{"` + escaped + `":true}]}`),
		"escaped JSON element": mcp.NewToolResultText(`{"outer":["` + escaped + `"]}`),
		"duplicate JSON key":   mcp.NewToolResultText(`{"value":"` + escaped + `","value":"safe","outer":[]}`),
		"after nested object":  mcp.NewToolResultText(`{"outer":[{},[],{"value":"` + escaped + `"}]}`),
	}
	for name, result := range tests {
		t.Run(name, func(t *testing.T) {
			g, err := sg.BeforeGatewayToolCall(ctx, nil, "dsh", "", "test", "fixture", "read", root, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			got := sg.AfterGatewayToolCall(ctx, g, "test", result, nil, false)
			content := got.Content[0].(mcp.TextContent).Text
			if !got.IsError || !strings.Contains(content, "PROTECTED_RESULT") || strings.Contains(content, fixture) || strings.Contains(content, escaped) {
				t.Fatal("strict mode did not return a neutral rejection")
			}
		})
	}
	safe := mcp.NewToolResultText(strings.Repeat("Sample DOI 10.1234/13812345678.\n", 22000))
	g, err := sg.BeforeGatewayToolCall(ctx, nil, "dsh", "", "test", "fixture", "read", root, "", nil)
	if err != nil || sg.AfterGatewayToolCall(ctx, g, "test", safe, nil, false) != safe {
		t.Fatal("strict changed a valid large publication result", err)
	}
}

func TestStrictGatewayProtectsStructuredOnlyResultsAndExactPaths(t *testing.T) {
	t.Setenv("RECALLDOCK_GUARDS_PRIVACY", "strict")
	ctx := context.Background()
	data, root := t.TempDir(), t.TempDir()
	sg := guard.NewGatewaySessionGuard(data)
	pre := func(args map[string]any) (guard.GatewayGuardContext, error) {
		return sg.BeforeGatewayToolCall(ctx, nil, "dsh", "", "gateway-test", "office", "read", root, "", args)
	}
	if _, err := pre(map[string]any{"path": "private-fixtures/secret.csv"}); err == nil {
		t.Fatal("protected path accepted")
	}
	g, err := pre(map[string]any{"path": "manuscript/private-fixtures-notes.md", "body": "See private-fixtures/secret.csv and author@example.org"})
	if err != nil {
		t.Fatalf("ordinary document rejected: %v", err)
	}
	native := &mcp.CallToolResult{
		Content:           []mcp.Content{mcp.TextContent{Type: "text", Text: `{"count":123}`}},
		StructuredContent: map[string]any{"credential": "ghp_" + "ABCD1234efgh5678ijkl"},
	}
	got := sg.AfterGatewayToolCall(ctx, g, "gateway-test", native, nil, false)
	if !got.IsError || got.StructuredContent != nil || len(got.Content) != 1 || native.IsError {
		t.Fatalf("structured-only credential was not rejected atomically")
	}
}
