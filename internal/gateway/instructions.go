package gateway

import (
	"fmt"
	"sort"
	"strings"

	"recalldock.local/recalldock/internal/opsstore"
)

const (
	maxGatewayInstructionsBytes     = 900
	maxToolsFindBackendsSuffixBytes = 260
	maxBackendDescSummaryBytes      = 48

	gatewayInstructionsHeader = "Prefer these MCP backends (tools_find -> tools_describe -> tools_call) BEFORE ad-hoc shell, DBus, or curl scripts:"
	baseToolsFindDescription  = "Prefer MCP backends before ad-hoc shell/DBus/curl. Find server/tool names (not memories) with short queries, then tools_describe(server,tool=name) and tools_call."
)

type visibleBackend struct {
	id   string
	host string
	desc string
}

func visibleEnabledBackends(p *Pool) []visibleBackend {
	if p == nil || strings.TrimSpace(p.RegistryPath) == "" {
		return nil
	}
	reg, err := p.registry()
	if err != nil {
		return nil
	}
	ids := make([]string, 0, len(reg.Servers))
	for id, cfg := range reg.Servers {
		if !cfg.Enabled {
			continue
		}
		if p.Host != "" && cfg.Host != "" && cfg.Host != p.Host {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]visibleBackend, 0, len(ids))
	for _, id := range ids {
		cfg := reg.Servers[id]
		out = append(out, visibleBackend{
			id:   id,
			host: cfg.Host,
			desc: cfg.Description,
		})
	}
	return out
}

// buildGatewayInstructions builds a compact, deterministic, prompt-injection-safe
// summary of enabled downstream MCP backends visible to the current host using
// only gateway.json and the local tool_catalog cache (never starting backends).
// The total UTF-8 byte length is strictly bounded to <= 900 bytes (~225 tokens).
func buildGatewayInstructions(p *Pool) string {
	backends := visibleEnabledBackends(p)
	if len(backends) == 0 {
		return ""
	}
	if text, complete := renderGatewayInstructions(p, backends, 3); complete {
		return text
	}
	// If all backends fit when sampling 2 balanced tools (1 query + 1 action) per
	// backend with descriptions, prefer keeping every backend visible without
	// dropping trailing servers into "+K more".
	if text, complete := renderGatewayInstructions(p, backends, 2); complete {
		return text
	}
	text, _ := renderGatewayInstructions(p, backends, 3)
	return text
}

func renderGatewayInstructions(p *Pool, backends []visibleBackend, descSamples int) (string, bool) {
	var b strings.Builder
	b.WriteString(gatewayInstructionsHeader)

	included := 0
	for i, backend := range backends {
		line := formatBackendInstructionLine(p, backend, descSamples)
		if line == "" {
			continue
		}
		remainingAfter := len(backends) - (i + 1)
		footerReserve := 0
		if remainingAfter > 0 {
			footerReserve = len(fmt.Sprintf("\n- ... (+%d more; call tools_find)", remainingAfter))
		}
		if b.Len()+1+len(line)+footerReserve > maxGatewayInstructionsBytes {
			remaining := len(backends) - i
			footer := fmt.Sprintf("\n- ... (+%d more; call tools_find)", remaining)
			if b.Len()+len(footer) <= maxGatewayInstructionsBytes {
				b.WriteString(footer)
			}
			return b.String(), false
		}
		b.WriteByte('\n')
		b.WriteString(line)
		included++
	}
	if included == 0 {
		return "", true
	}
	return b.String(), true
}

// buildToolsFindDescription appends a strictly bounded (<= 260 bytes) list of
// visible enabled backend IDs to tools_find's base description so hosts that do
// not inject MCP initialize.instructions into model prompts still expose backend
// discoverability.
func buildToolsFindDescription(p *Pool) string {
	suffix := buildToolsFindBackendsSuffix(p)
	if suffix == "" {
		return baseToolsFindDescription
	}
	return baseToolsFindDescription + suffix
}

func buildToolsFindBackendsSuffix(p *Pool) string {
	backends := visibleEnabledBackends(p)
	if len(backends) == 0 {
		return ""
	}
	const prefix = " Backends: "
	var b strings.Builder
	b.WriteString(prefix)
	added := 0
	for i, backend := range backends {
		safeID := sanitizeGatewayMeta(backend.id)
		if safeID == "" {
			continue
		}
		sep := ""
		if added > 0 {
			sep = ", "
		}
		remainingAfter := len(backends) - (i + 1)
		moreReserve := 0
		if remainingAfter > 0 {
			moreReserve = len(fmt.Sprintf(", ... (+%d more)", remainingAfter))
		}
		if b.Len()+len(sep)+len(safeID)+moreReserve > maxToolsFindBackendsSuffixBytes {
			remaining := len(backends) - i
			more := fmt.Sprintf("... (+%d more)", remaining)
			if added > 0 {
				more = ", " + more
			}
			if b.Len()+len(more) <= maxToolsFindBackendsSuffixBytes {
				b.WriteString(more)
			}
			break
		}
		b.WriteString(sep)
		b.WriteString(safeID)
		added++
	}
	if added == 0 {
		return ""
	}
	return b.String()
}

func formatBackendInstructionLine(p *Pool, backend visibleBackend, descSamples int) string {
	safeID := sanitizeGatewayMeta(backend.id)
	if safeID == "" {
		return ""
	}
	desc := meaningfulBackendDescription(backend.id, backend.host, backend.desc)

	var records []opsstore.ToolRecord
	if p != nil && p.Ops != nil {
		if loaded, err := p.Ops.LoadCatalog(backend.id); err == nil {
			records = loaded
		}
	}

	maxSamples := 4
	if desc != "" {
		maxSamples = descSamples
		if maxSamples <= 0 {
			maxSamples = 3
		}
	}
	samples := sampleCoreTools(records, maxSamples)

	switch {
	case desc != "" && len(samples) > 0:
		return fmt.Sprintf("- %s (%d): %s [%s]", safeID, len(records), desc, strings.Join(samples, ", "))
	case len(samples) > 0:
		return fmt.Sprintf("- %s (%d): %s", safeID, len(records), strings.Join(samples, ", "))
	case desc != "":
		return fmt.Sprintf("- %s: %s", safeID, desc)
	default:
		return fmt.Sprintf("- %s", safeID)
	}
}

// sanitizeGatewayMeta restricts untrusted backend metadata to an explicit ASCII
// whitelist ([A-Za-z0-9_.,:/ -]) and collapses whitespace to prevent prompt
// injection or newline breakout in instructions/descriptions.
func sanitizeGatewayMeta(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	lastSpace := true
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		allowed := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == ',' || c == ':' || c == '/' || c == '-'
		if allowed {
			b.WriteByte(c)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

// meaningfulBackendDescription strips uninformative placeholder strings like
// "dsh: nelson" or "codex: tinyfish-tinyfish" and clips meaningful labels to a
// compact ASCII byte cap.
func meaningfulBackendDescription(id, host, rawDesc string) string {
	clean := sanitizeGatewayMeta(rawDesc)
	if clean == "" {
		return ""
	}
	if isPlaceholderBackendDesc(id, host, clean) {
		return ""
	}
	if len(clean) <= maxBackendDescSummaryBytes {
		return clean
	}
	cut := strings.LastIndexByte(clean[:maxBackendDescSummaryBytes], ' ')
	if cut >= maxBackendDescSummaryBytes/2 {
		return strings.TrimRight(clean[:cut], " ,:/-")
	}
	return strings.TrimRight(clean[:maxBackendDescSummaryBytes], " ,:/-")
}

func isPlaceholderBackendDesc(id, host, clean string) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		s = strings.ReplaceAll(s, "_", "-")
		return s
	}
	nClean := norm(clean)
	nID := norm(id)
	if nClean == nID {
		return true
	}
	parts := strings.SplitN(clean, ":", 2)
	if len(parts) != 2 {
		return false
	}
	prefix := norm(parts[0])
	rest := norm(parts[1])
	if rest == "" {
		return true
	}
	nHost := norm(host)
	isHostPrefix := (nHost != "" && prefix == nHost) ||
		prefix == "dsh" || prefix == "codex" || prefix == "claude-code" || prefix == "claude" || prefix == "antigravity"
	if !isHostPrefix {
		return false
	}
	if rest == nID || strings.HasSuffix(nID, "-"+rest) || strings.HasPrefix(rest, nID) {
		return true
	}
	if strings.Contains(nID, rest) {
		return true
	}
	return false
}

var demotedToolExact = map[string]struct{}{
	"doctor":           {},
	"doctor_tool":      {},
	"status":           {},
	"batch_status":     {},
	"js_reset":         {},
	"health":           {},
	"history_control":  {},
	"doc_close":        {},
	"doc_redo":         {},
	"doc_recent":       {},
	"turn_ended":       {},
	"set_turn_context": {},
}

var demotedToolPrefixes = []string{
	"cancel_",
	"batch_cancel",
	"delete_",
	"remove_",
	"close_",
	"reset_",
	"clear_",
	"revoke_",
	"disable_",
	"pause_",
	"resume_",
	"approval_",
}

// Primary query/read tools surfaced first so models immediately see inspection
// capabilities (e.g. list_windows_tool, list_windows, search, fetch_content).
var topQueryToolExact = map[string]struct{}{
	"list_windows_tool": {},
	"list_windows":      {},
	"search":            {},
	"fetch_content":     {},
	"fetch":             {},
	"doc_open":          {},
	"mem_search":        {},
	"mem_context":       {},
	"lsp_definition":    {},
}

var secondaryQueryToolExact = map[string]struct{}{
	"mem_get_observation": {},
	"lsp_hover":           {},
	"lsp_references":      {},
	"lsp_diagnostics":     {},
	"get_window_state":    {},
	"get_app_state":       {},
	"list_apps":           {},
	"active_window_tool":  {},
	"focused_window":      {},
	"doc_info":            {},
	"doc_list_open":       {},
}

var queryToolPrefixes = []string{
	"list_",
	"get_",
	"search",
	"fetch",
	"read_",
	"find_",
	"query_",
	"inspect_",
	"mem_search",
	"mem_context",
	"mem_get_",
	"mem_review",
	"mem_current_",
	"mem_suggest_",
	"lsp_",
	"doc_open",
	"doc_list_",
	"doc_info",
	"active_window",
	"focused_",
}

// Primary action tools paired alongside query tools.
var topActionToolExact = map[string]struct{}{
	"capture":            {},
	"screenshot":         {},
	"click":              {},
	"js":                 {},
	"sudo_run":           {},
	"doc_save":           {},
	"doc_export_pdf":     {},
	"run_web_automation": {},
	"run_deep_research":  {},
}

var secondaryActionToolExact = map[string]struct{}{
	"click_element": {},
	"type_text":     {},
	"press_key":     {},
	"drag":          {},
	"scroll":        {},
	"batch_execute": {},
	"doc_create":    {},
}

var primaryActionPrefixes = []string{
	"run_",
	"write_",
	"edit_",
	"create_",
	"open_",
	"capture",
	"click",
	"doc_",
	"mem_",
	"sudo_",
	"activate",
	"type_",
	"drag",
	"scroll",
}

func isDemotedTool(lower string) bool {
	if _, ok := demotedToolExact[lower]; ok {
		return true
	}
	for _, pfx := range demotedToolPrefixes {
		if strings.HasPrefix(lower, pfx) {
			return true
		}
	}
	return strings.HasSuffix(lower, "_status") || strings.HasSuffix(lower, "_cancel") || strings.HasSuffix(lower, "_reset") || strings.HasSuffix(lower, "_doctor")
}

func queryToolTier(lower string) (int, bool) {
	if _, ok := topQueryToolExact[lower]; ok {
		return 0, true
	}
	if _, ok := secondaryQueryToolExact[lower]; ok {
		return 5, true
	}
	for _, pfx := range queryToolPrefixes {
		if strings.HasPrefix(lower, pfx) {
			return 10, true
		}
	}
	return 0, false
}

func actionToolTier(lower string) int {
	if _, ok := topActionToolExact[lower]; ok {
		return 0
	}
	if _, ok := secondaryActionToolExact[lower]; ok {
		return 5
	}
	for _, pfx := range primaryActionPrefixes {
		if strings.HasPrefix(lower, pfx) {
			return 10
		}
	}
	return 20
}

type rankedTool struct {
	name string
	tier int
}

func sortRankedTools(items []rankedTool) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].tier != items[j].tier {
			return items[i].tier < items[j].tier
		}
		if len(items[i].name) != len(items[j].name) {
			return len(items[i].name) < len(items[j].name)
		}
		return items[i].name < items[j].name
	})
}

// sampleCoreTools selects up to maxSamples representative cached tool names
// balancing query/read tools and action tools while demoting admin/cancel/
// status/doctor tools. When both query and action tools exist, at least one
// query tool is guaranteed in the leading slot(s) before action tools fill the
// remaining capacity.
func sampleCoreTools(records []opsstore.ToolRecord, maxSamples int) []string {
	if len(records) == 0 || maxSamples <= 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(records))
	var queries, actions, demoted []rankedTool
	for _, rec := range records {
		clean := sanitizeGatewayMeta(rec.Name)
		clean = strings.ReplaceAll(clean, " ", "")
		clean = strings.ReplaceAll(clean, ",", "")
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		lower := strings.ToLower(clean)
		if isDemotedTool(lower) {
			demoted = append(demoted, rankedTool{name: clean, tier: 30})
		} else if qTier, ok := queryToolTier(lower); ok {
			queries = append(queries, rankedTool{name: clean, tier: qTier})
		} else {
			actions = append(actions, rankedTool{name: clean, tier: actionToolTier(lower)})
		}
	}
	sortRankedTools(queries)
	sortRankedTools(actions)
	sortRankedTools(demoted)

	result := make([]string, 0, maxSamples)
	qIdx, aIdx, dIdx := 0, 0, 0

	// 1. Guarantee at least one leading query/read tool when available.
	if qIdx < len(queries) && len(result) < maxSamples {
		result = append(result, queries[qIdx].name)
		qIdx++
	}
	// 2. Include additional top-tier query tools (tier 0) while leaving at least
	//    one slot for an action tool when actions exist (e.g. search + fetch_content + run_web_automation).
	for qIdx < len(queries) && queries[qIdx].tier == 0 && len(result) < maxSamples {
		if len(actions) > 0 && len(result) >= maxSamples-1 {
			break
		}
		result = append(result, queries[qIdx].name)
		qIdx++
	}
	// 3. Pair with top action tools.
	for aIdx < len(actions) && len(result) < maxSamples {
		result = append(result, actions[aIdx].name)
		aIdx++
	}
	// 4. Fill any remaining slots with secondary queries, then demoted tools.
	for qIdx < len(queries) && len(result) < maxSamples {
		result = append(result, queries[qIdx].name)
		qIdx++
	}
	for dIdx < len(demoted) && len(result) < maxSamples {
		result = append(result, demoted[dIdx].name)
		dIdx++
	}
	return result
}
