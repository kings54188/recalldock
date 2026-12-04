package guard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/mark3labs/mcp-go/mcp"
	"recalldock.local/recalldock/internal/continuity"
	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/privacy"
	"recalldock.local/recalldock/internal/retry"
	"recalldock.local/recalldock/internal/verifier"
)

var gatewayCallCounter atomic.Uint64

// The gateway rejects raw backend frames larger than this.
const gatewayInspectionLimit = 8 << 20

type GatewayGuardContext struct {
	Switches  RuntimeSwitches
	allowlist PrivacyAllowlist
	scope     continuity.Scope
	opID      string
	opType    string
	store     *continuity.FramedWALStore
}

type GatewaySessionGuard struct {
	dataDir  string
	retry    *retry.Guard
	warnings *privacy.WarnDeduplicator
}

func NewGatewaySessionGuard(dataDir string) *GatewaySessionGuard {
	return &GatewaySessionGuard{
		dataDir:  dataDir,
		retry:    retry.NewGuard(retry.DefaultPolicy()),
		warnings: privacy.NewWarnDeduplicator(dataDir, privacy.DefaultWarnCooldownTTL),
	}
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	rel, err := filepath.Rel(CanonicalPath(b), CanonicalPath(a))
	if err == nil && rel == "." {
		return true
	}
	aInfo, aErr := os.Stat(a)
	bInfo, bErr := os.Stat(b)
	return aErr == nil && bErr == nil && os.SameFile(aInfo, bInfo)
}

func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(CanonicalPath(parent), CanonicalPath(child))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isProtectedCredentialPath(root, target string, allowPaths []string) bool {
	if home, err := os.UserHomeDir(); err == nil {
		for _, name := range []string{".ssh", ".gnupg", ".aws"} {
			if containsPath(filepath.Join(home, name), target) {
				return true
			}
		}
	}
	return filepath.IsAbs(root) && containsPath(filepath.Join(root, "private-fixtures"), target) &&
		!privacy.MatchAllowlistPath(CanonicalPath(target), CanonicalPath(root), allowPaths)
}

// BeforeGatewayToolCall keeps arguments intact. An explicit, existing Work
// lane associates this side effect with a durable intent.
func (sg *GatewaySessionGuard) BeforeGatewayToolCall(ctx context.Context, ops *opsstore.Store, host, hostSessionID, gatewaySessionID, serverName, toolName, root, lane string, args map[string]any) (GatewayGuardContext, error) {
	eff := ResolveEffective(sg.dataDir, "gateway", root)
	g := GatewayGuardContext{Switches: eff.Switches, allowlist: eff.Allowlist}
	if !g.Switches.AnyEnabled() {
		return g, nil
	}
	if IsProtectedGuardConfigMutation(sg.dataDir, root, args) {
		return g, errors.New("[RecallDock Guard:GUARD_CONFIG_SELF_MODIFICATION_DENIED] Use the operator CLI or UI to manage guards.json.")
	}
	if g.Switches.Privacy != PrivacyOff {
		var rules []string
		for _, target := range extractTargetPaths(root, args) {
			if isProtectedCredentialPath(root, target, g.allowlist.Paths) {
				rules = append(rules, "protected_path_scope")
				break
			}
		}
		if len(rules) == 0 || g.Switches.Privacy == PrivacyWarn {
			pctx, cancel := context.WithTimeout(ctx, perModuleTimeout)
			rules = append(rules, scanGatewayValue(pctx, args, g.allowlist.Prefixes)...)
			cancel()
		}
		if err := sg.applyPrivacy(g.Switches.Privacy, gatewaySessionID, "arguments", rules); err != nil {
			return g, err
		}
	}

	if g.Switches.Continuity == ContinuityOff || strings.TrimSpace(lane) == "" {
		return g, nil
	}
	store, err := continuity.NewFramedWALStore(sg.dataDir, 64)
	if err != nil {
		return g, err
	}
	opID := fmt.Sprintf("%s-%d", gatewaySessionID, gatewayCallCounter.Add(1))
	opType := "mcp:" + serverName + "." + toolName
	err = store.WithLane(ctx, root, lane, func(journal *continuity.LockedLane) error {
		dbCtx, cancel := context.WithTimeout(ctx, perModuleTimeout)
		defer cancel()
		scope, ok := continuity.ResolveScopeEnrollmentContext(dbCtx, ops, host, hostSessionID, root, lane, false)
		if !ok {
			return errors.New("[RecallDock Continuity Guard] work_lane must name an active or blocked Work lane under root.")
		}
		_, err := continuity.PrepareSideEffect(journal, scope, opID, "att-1", opType, "", 0, g.Switches.Continuity == ContinuityStrict)
		if err != nil {
			return errors.New("[RecallDock Continuity Guard] Gateway call refused because intent could not be recorded.")
		}
		g.scope, g.store, g.opID, g.opType = scope, store, opID, opType
		return nil
	})
	if err != nil {
		return g, err
	}
	return g, nil
}

// ExecuteGatewayCallWithSafeRetry retries only a verified startup transport
// failure. Errors from policy checks, tools/list and tools/call stay native.
func (sg *GatewaySessionGuard) ExecuteGatewayCallWithSafeRetry(ctx context.Context, sw RuntimeSwitches, invoke func() (*mcp.CallToolResult, string, error)) (*mcp.CallToolResult, string, error) {
	if !sw.Retry {
		return invoke()
	}
	var result *mcp.CallToolResult
	var lease string
	var callErr error
	_, err := sg.retry.Execute(ctx, retry.OperationSpec{}, func(_ int) (bool, error) {
		result, lease, callErr = invoke()
		if ctx.Err() != nil || !errors.Is(callErr, retry.ErrPreDispatchTransient) {
			// Returning nil stops retry attempts. The native error is returned below.
			return false, nil
		}
		return true, callErr
	})
	if err != nil {
		return result, lease, err
	}
	return result, lease, callErr
}

// CommitWork holds the journal lock from verification through the SQLite
// checkpoint commit. The callback runs without an existing SQLite transaction.
func CommitWork(ctx context.Context, dataDir, host, hostSessionID, root, lane, status string, commit func(context.Context) (opsstore.Snapshot, error)) (opsstore.Snapshot, error) {
	if !strings.EqualFold(strings.TrimSpace(status), "completed") || !filepath.IsAbs(root) || strings.TrimSpace(lane) == "" {
		return commit(ctx)
	}
	journal, err := continuity.NewFramedWALStore(dataDir, 64)
	if err != nil {
		return opsstore.Snapshot{}, err
	}
	var snap opsstore.Snapshot
	err = journal.WithLane(ctx, root, lane, func(l *continuity.LockedLane) error {
		if err := verifyWorkCompletion(ctx, l, dataDir, host, hostSessionID, root, lane); err != nil {
			return err
		}
		var err error
		snap, err = commit(ctx)
		return err
	})
	return snap, err
}

func VerifyWorkCheckpointCompletion(ctx context.Context, dataDir, host, hostSessionID, root, lane, status string) error {
	_, err := CommitWork(ctx, dataDir, host, hostSessionID, root, lane, status, func(context.Context) (opsstore.Snapshot, error) { return opsstore.Snapshot{}, nil })
	return err
}

func verifyWorkCompletion(ctx context.Context, journal *continuity.LockedLane, dataDir, host, hostSessionID, root, lane string) error {
	eff := ResolveEffective(dataDir, "gateway", root)
	if !eff.Switches.Verifier {
		return nil
	}
	scope := continuity.Scope{Host: host, SessionID: hostSessionID, Root: CanonicalPath(root), Lane: strings.TrimSpace(lane), ExplicitEnrolled: true}
	vctx, cancel := context.WithTimeout(ctx, perModuleTimeout)
	defer cancel()
	contract := LoadOperatorContract(dataDir, scope.Root, scope.Lane)
	rec, err := verifier.VerifyOnDemand(vctx, journal, scope, true, false, contract)
	if errors.Is(err, continuity.ErrWALMiddleCorruption) {
		return errors.New("[RecallDock Task Verifier:CONTINUITY_WAL_CORRUPT] Inspect the damaged lane journal before marking it completed.")
	}
	if err != nil {
		return errors.New("[RecallDock Task Verifier:CONTINUITY_WAL_UNAVAILABLE] Verify the lane journal before marking it completed.")
	}
	if rec.Status == verifier.StatusFailed || (rec.Status == verifier.StatusUnknown && contract != nil) || rec.ReasonCode == "UNCONFIRMED_IN_FLIGHT_SIDE_EFFECTS" {
		return fmt.Errorf("[RecallDock Task Verifier:%s] cannot mark lane %q completed: %s", rec.ReasonCode, lane, rec.Message)
	}
	return nil
}

// AfterGatewayToolCall persists the execution outcome before applying privacy
// at the response boundary. Allowed responses preserve every backend field.
func (sg *GatewaySessionGuard) AfterGatewayToolCall(ctx context.Context, g GatewayGuardContext, gatewaySessionID string, result *mcp.CallToolResult, callErr error, outcomeUnknown bool) *mcp.CallToolResult {
	if g.store != nil {
		state := continuity.StateAcknowledged
		switch {
		case outcomeUnknown || (callErr == nil && result != nil && result.IsError):
			state = continuity.StateUnknown
		case callErr != nil:
			state = continuity.StateFailed
		}
		if _, err := g.store.RecordEvent(g.scope, continuity.Record{
			OpID: g.opID, AttemptID: "att-1", Kind: continuity.KindSideEffect, OpType: g.opType, State: state,
		}, g.Switches.Continuity == ContinuityStrict); err != nil {
			fmt.Fprintln(os.Stderr, "[recalldock continuity] outcome unrecorded; inspect prepared intent")
		}
	}

	if g.Switches.Privacy == PrivacyOff || result == nil || callErr != nil {
		return result
	}
	pctx, cancel := context.WithTimeout(ctx, perModuleTimeout)
	defer cancel()
	prefixes := g.allowlist.Prefixes
	rules := scanGatewayValue(pctx, result.StructuredContent, prefixes)
	if result.Meta != nil {
		rules = append(rules, scanGatewayValue(pctx, result.Meta, prefixes)...)
	}
	for _, item := range result.Content {
		if text, ok := mcp.AsTextContent(item); ok {
			rules = append(rules, scanGatewayPayload(pctx, text.Text, prefixes)...)
		}
		if embedded, ok := mcp.AsEmbeddedResource(item); ok {
			if resource, ok := embedded.Resource.(mcp.TextResourceContents); ok {
				rules = append(rules, scanGatewayPayload(pctx, resource.Text, prefixes)...)
			}
		}
	}
	if err := sg.applyPrivacy(g.Switches.Privacy, gatewaySessionID, "result", rules); err != nil {
		return mcp.NewToolResultError("[RecallDock Privacy Guard:PROTECTED_RESULT] Backend tool was dispatched; result withheld. Verify its outcome before retrying.")
	}
	return result
}

func scanGatewayPayload(ctx context.Context, text string, prefixes []string) []string {
	if len(text) <= gatewayInspectionLimit {
		trimmed := strings.TrimSpace(text)
		if (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "\"")) && json.Valid([]byte(trimmed)) {
			// Preserve each decoded key and string, including duplicate keys
			// that would disappear if unmarshaled into a map.
			decoder := json.NewDecoder(strings.NewReader(trimmed))
			decoder.UseNumber()
			var rules []string
			for {
				if ctx.Err() != nil {
					return append(rules, "inspection_incomplete")
				}
				token, err := decoder.Token()
				if errors.Is(err, io.EOF) {
					return rules
				}
				if err != nil {
					return append(rules, "inspection_incomplete")
				}
				if decoded, ok := token.(string); ok {
					rules = append(rules, scanGatewayText(ctx, decoded, prefixes)...)
				}
			}
		}
	}
	return scanGatewayText(ctx, text, prefixes)
}

func scanGatewayValue(ctx context.Context, value any, prefixes []string) []string {
	rules := make(map[string]struct{})
	var visit func(any)
	visit = func(value any) {
		if ctx.Err() != nil {
			rules["inspection_incomplete"] = struct{}{}
			return
		}
		switch v := value.(type) {
		case string:
			for _, rule := range scanGatewayText(ctx, v, prefixes) {
				rules[rule] = struct{}{}
			}
		case map[string]any:
			for key, item := range v {
				visit(key)
				visit(item)
				if ctx.Err() != nil {
					return
				}
			}
		case []any:
			for _, item := range v {
				visit(item)
				if ctx.Err() != nil {
					return
				}
			}
		case nil, bool, float64:
		default:
			raw, err := json.Marshal(v)
			var decoded any
			if err != nil || json.Unmarshal(raw, &decoded) != nil {
				rules["inspection_incomplete"] = struct{}{}
				return
			}
			visit(decoded)
		}
	}
	visit(value)
	out := make([]string, 0, len(rules))
	for rule := range rules {
		out = append(out, rule)
	}
	return out
}

func scanGatewayText(ctx context.Context, text string, prefixes []string) []string {
	// Match the maximum raw MCP response frame. JSON decoding cannot enlarge
	// individual strings beyond the size of their source frame.
	findings, _, err := privacy.ScanText(ctx, text, privacy.ScanOptions{
		AllowPrefixes: prefixes, CredentialBoundary: true, MaxInspectBytes: gatewayInspectionLimit,
	})
	if err != nil {
		return []string{"inspection_incomplete"}
	}
	rules := make([]string, 0, len(findings))
	for _, finding := range findings {
		rules = append(rules, finding.RuleID)
	}
	return rules
}

func (sg *GatewaySessionGuard) applyPrivacy(mode PrivacyMode, session, surface string, rules []string) error {
	if len(rules) == 0 {
		return nil
	}
	if mode == PrivacyStrict {
		return errors.New("[RecallDock Privacy Guard:PROTECTED_DATA] Credential inspection found protected data or could not complete. Backend tool was not dispatched.")
	}
	slices.Sort(rules)
	if novel := sg.warnings.FilterUnseenRules(session, surface, slices.Compact(rules)); len(novel) > 0 {
		fmt.Fprintf(os.Stderr, "[recalldock privacy] %q (%s)\n", surface, strings.Join(novel, ","))
	}
	return nil
}
