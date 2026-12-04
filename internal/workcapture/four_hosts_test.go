package workcapture

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"recalldock.local/recalldock/internal/opsstore"
)

func TestClaudeLocateParseNoiseFilteringAndLargeTailWindow(t *testing.T) {
	projDir := t.TempDir()
	claudeRoot := t.TempDir()
	encDir := filepath.Join(claudeRoot, encodeClaudeProjectDir(projDir))
	if err := os.MkdirAll(filepath.Join(encDir, "sess-claude-001", "subagents"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Subagent log with newer mtime must be excluded by locateClaudeSession.
	subPath := filepath.Join(encDir, "sess-claude-001", "subagents", "agent-a999.jsonl")
	if err := os.WriteFile(subPath, []byte(`{"type":"user","cwd":`+mustJSON(projDir)+`,"sessionId":"subagent-should-ignore","message":{"role":"user","content":"subagent prompt"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Main Claude Code session log (> 4 MiB) with heavy api-request-blob/thinking/meta noise.
	mainPath := filepath.Join(encDir, "sess-claude-001.jsonl")
	var b strings.Builder
	b.WriteString(`{"type":"last-prompt","sessionId":"sess-claude-001","lastPrompt":"ignored"}` + "\n")
	b.WriteString(`{"type":"attachment","cwd":` + mustJSON(projDir) + `,"sessionId":"sess-claude-001","attachment":{"hookEvent":"SessionStart"}}` + "\n")
	b.WriteString(`{"type":"user","cwd":` + mustJSON(projDir) + `,"sessionId":"sess-claude-001","isMeta":true,"message":{"role":"user","content":[{"type":"text","text":"META_NOISE_SHOULD_SKIP"}]}}` + "\n")
	b.WriteString(`{"type":"user","cwd":` + mustJSON(projDir) + `,"sessionId":"sess-claude-001","isSidechain":true,"message":{"role":"user","content":"SIDECHAIN_NOISE_SHOULD_SKIP"}}` + "\n")
	b.WriteString(`{"type":"user","cwd":` + mustJSON(projDir) + `,"sessionId":"sess-claude-001","message":{"role":"user","content":"Fix payment retry bug and add unit tests"}}` + "\n")

	// Pad > 4.2 MiB of api-request-blob noise so tail-window truncation triggers!
	blobNoise := strings.Repeat("NOISE_API_BLOB_PADDING_", 2000) // ~46 KB per line
	for i := 0; i < 95; i++ {
		b.WriteString(`{"type":"api-request-blob","sessionId":"sess-claude-001","message":{"role":"system","content":[{"type":"text","text":"` + blobNoise + `"}]}}` + "\n")
	}
	b.WriteString(`{"type":"api-request","sessionId":"sess-claude-001","params":{"model":"claude"}}` + "\n")
	b.WriteString(`{"type":"file-history-snapshot","sessionId":"sess-claude-001"}` + "\n")
	b.WriteString(`{"type":"cost-state","sessionId":"sess-claude-001"}` + "\n")
	b.WriteString(`{"type":"system","subtype":"turn_duration","cwd":` + mustJSON(projDir) + `,"sessionId":"sess-claude-001"}` + "\n")

	// Recent real work in tail window (including secret redaction & sensitive path skip + Bash failure).
	b.WriteString(`{"type":"assistant","cwd":` + mustJSON(projDir) + `,"sessionId":"sess-claude-001","message":{"role":"assistant","content":[{"type":"thinking","thinking":"SECRET_THINKING_SHOULD_NOT_APPEAR"},{"type":"text","text":"Updating retry logic and running go test."},{"type":"tool_use","id":"tu-todo","name":"TodoWrite","input":{"todos":[{"content":"Patch retry loop","status":"done"},{"content":"Fix failing test","status":"in_progress"}]}},{"type":"tool_use","id":"tu-edit","name":"Edit","input":{"file_path":"internal/pay/retry.go"}},{"type":"tool_use","id":"tu-env","name":"Edit","input":{"file_path":".env.production"}},{"type":"tool_use","id":"tu-bash","name":"Bash","input":{"command":"go test ./internal/pay/...","description":"Run payment tests"}}]}}` + "\n")
	b.WriteString(`{"type":"user","cwd":` + mustJSON(projDir) + `,"sessionId":"sess-claude-001","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu-bash","is_error":true,"content":"exit code 1\nFAIL internal/pay: api_key=sk-testfake1234567890abcdef"}]}}` + "\n")
	b.WriteString(`{"type":"user","cwd":` + mustJSON(projDir) + `,"sessionId":"sess-claude-001","message":{"role":"user","content":[{"type":"text","text":"Please inspect the failing assertion in retry_test.go"}]}}` + "\n")
	b.WriteString(`{"type":"assistant","cwd":` + mustJSON(projDir) + `,"sessionId":"sess-claude-001","message":{"role":"assistant","content":[{"type":"text","text":"Found nil pointer on backoff timer; preparing patch."}]}}` + "\n")

	if err := os.WriteFile(mainPath, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	// Make subagent strictly newer than main to ensure exclusion is structural, not mtime luck.
	newer := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(subPath, newer, newer)

	card, err := Capture(context.Background(), CaptureOptions{
		CWD:               projDir,
		Host:              HostClaudeCode,
		ClaudeProjectsDir: claudeRoot,
	})
	if err != nil {
		t.Fatalf("Capture(claude-code) failed: %v", err)
	}
	if card.Host != HostClaudeCode || card.SessionID != "sess-claude-001" {
		t.Fatalf("unexpected host/session: host=%q session=%q", card.Host, card.SessionID)
	}
	if card.CharCount > DefaultMaxChars {
		t.Fatalf("card exceeded maxChars: %d > %d", card.CharCount, DefaultMaxChars)
	}
	if !strings.Contains(card.Rendered, "Fix payment retry bug") {
		t.Fatalf("missing head OriginalGoal in card:\n%s", card.Rendered)
	}
	if !strings.Contains(card.Rendered, "internal/pay/retry.go") {
		t.Fatalf("missing edited file path:\n%s", card.Rendered)
	}
	if !strings.Contains(card.Rendered, "go test ./internal/pay/...") {
		t.Fatalf("missing bash command:\n%s", card.Rendered)
	}
	if !strings.Contains(card.Rendered, "Fix failing test") {
		t.Fatalf("missing TodoWrite checklist item:\n%s", card.Rendered)
	}
	if !strings.Contains(card.Rendered, "Found nil pointer on backoff timer") {
		t.Fatalf("missing assistant reply:\n%s", card.Rendered)
	}
	if strings.Contains(card.Rendered, "SECRET_THINKING_SHOULD_NOT_APPEAR") ||
		strings.Contains(card.Rendered, "META_NOISE_SHOULD_SKIP") ||
		strings.Contains(card.Rendered, "SIDECHAIN_NOISE_SHOULD_SKIP") ||
		strings.Contains(card.Rendered, "sk-testfake1234567890abcdef") ||
		strings.Contains(card.Rendered, ".env.production") {
		t.Fatalf("noise or secret leaked into card:\n%s", card.Rendered)
	}
	if card.SkippedSensitive == 0 {
		t.Fatalf("expected skipped sensitive path count > 0")
	}
	if len(card.ParseWarnings) == 0 || card.SectionStatus["parse_warnings"] == "" || !strings.Contains(card.Rendered, "Parse note:") {
		t.Fatalf("expected tail-window ParseWarnings to surface in card & section_status, got warnings=%v status=%v\n%s",
			card.ParseWarnings, card.SectionStatus, card.Rendered)
	}
}

func TestCodexLocateParseStructuredAndLegacyFallback(t *testing.T) {
	projDir := t.TempDir()
	codexRoot := t.TempDir()
	dayDir := filepath.Join(codexRoot, "2026", "12", "04")
	archivedDir := filepath.Join(codexRoot, "archived_sessions")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(archivedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Archived session must be ignored even if newer.
	archPath := filepath.Join(archivedDir, "rollout-archived.jsonl")
	if err := os.WriteFile(archPath, []byte(`{"type":"session_meta","payload":{"id":"archived-id","cwd":`+mustJSON(projDir)+`}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Modern structured Codex rollout (> 4 MiB) with both response_item and item_completed (must not double-count!).
	rolloutPath := filepath.Join(dayDir, "rollout-2026-12-04T10-00-00-codex-sess-001.jsonl")
	var b strings.Builder
	b.WriteString(`{"type":"session_meta","payload":{"id":"codex-sess-001","session_id":"codex-sess-001","cwd":` + mustJSON(projDir) + `,"base_instructions":{"text":"GIANT_BASE_INSTRUCTIONS_NOISE"}}}` + "\n")
	b.WriteString(`{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"DEVELOPER_PROMPT_NOISE"}]}}` + "\n")
	b.WriteString(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Implement bounded codex parser"}]}}` + "\n")
	b.WriteString(`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"input_text","text":"Implement bounded codex parser"}]}}}` + "\n")

	// Pad > 4.2 MiB of reasoning/token_usage_record noise so tail-window triggers.
	encNoise := strings.Repeat("ENCRYPTED_REASONING_BLOB_", 2000)
	for i := 0; i < 90; i++ {
		b.WriteString(`{"type":"response_item","payload":{"type":"reasoning","encrypted_content":"` + encNoise + `"}}` + "\n")
		b.WriteString(`{"type":"token_usage_record","payload":{"session_id":"codex-sess-001"}}` + "\n")
		b.WriteString(`{"type":"event_msg","payload":{"type":"token_count","info":{}}}` + "\n")
	}
	b.WriteString(`{"type":"world_state","payload":{"full":true}}` + "\n")
	b.WriteString(`{"type":"turn_context","payload":{"cwd":` + mustJSON(projDir) + `}}` + "\n")

	// Duplicate response_item + structured item_completed in tail window.
	b.WriteString(`{"type":"response_item","payload":{"type":"custom_tool_call","call_id":"c1","name":"exec","input":"go test ./internal/workcapture/..."}}` + "\n")
	b.WriteString(`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","changes":[{"path":"internal/workcapture/codex.go","kind":"add"}],"status":"completed"}}}` + "\n")
	fakeGh := "ghp_" + "1234567890abcdef1234567890abcdef1234"
	b.WriteString(`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","command":"go test ./internal/workcapture/...","exit_code":1,"status":"failed","aggregated_output":"FAIL TestCodex: token=` + fakeGh + `"}}}` + "\n")
	b.WriteString(`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"McpToolCall","server":"recalldock","tool":"work_read","status":"failed","result":{"isError":true,"content":[{"type":"text","text":"lane not found"}]}}}}` + "\n")
	b.WriteString(`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","content":[{"type":"output_text","text":"Investigating TestCodex failure."}]}}}` + "\n")
	b.WriteString(`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Investigating TestCodex failure."}]}}` + "\n")

	if err := os.WriteFile(rolloutPath, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	newer := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(archPath, newer, newer)

	card, err := Capture(context.Background(), CaptureOptions{
		CWD:              projDir,
		Host:             HostCodex,
		CodexSessionsDir: codexRoot,
	})
	if err != nil {
		t.Fatalf("Capture(codex) failed: %v", err)
	}
	if card.Host != HostCodex || card.SessionID != "codex-sess-001" {
		t.Fatalf("unexpected codex host/session: host=%q sid=%q", card.Host, card.SessionID)
	}
	if card.CharCount > DefaultMaxChars {
		t.Fatalf("card exceeded maxChars: %d > %d", card.CharCount, DefaultMaxChars)
	}
	if !strings.Contains(card.Rendered, "Implement bounded codex parser") {
		t.Fatalf("missing head OriginalGoal:\n%s", card.Rendered)
	}
	if !strings.Contains(card.Rendered, "internal/workcapture/codex.go") {
		t.Fatalf("missing FileChange path:\n%s", card.Rendered)
	}
	if !strings.Contains(card.Rendered, "(exit=1) go test ./internal/workcapture/...") {
		t.Fatalf("missing CommandExecution exit_code:\n%s", card.Rendered)
	}
	if strings.Contains(card.Rendered, "DEVELOPER_PROMPT_NOISE") ||
		strings.Contains(card.Rendered, "GIANT_BASE_INSTRUCTIONS_NOISE") ||
		strings.Contains(card.Rendered, fakeGh) {
		t.Fatalf("noise or secret leaked into codex card:\n%s", card.Rendered)
	}
	if len(card.ParseWarnings) == 0 || !strings.Contains(card.Rendered, "Parse note:") {
		t.Fatalf("expected tail-window ParseWarnings in codex card:\n%s", card.Rendered)
	}

	// Verify no duplicate command counting when both response_item and item_completed appear.
	parsed, err := parseCodexSession(rolloutPath, "codex-sess-001")
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Telemetry.TotalCommands != 1 {
		t.Fatalf("expected exactly 1 command (no duplicate counting), got %d", parsed.Telemetry.TotalCommands)
	}

	// Also verify legacy Codex format (response_item only, no item_completed).
	legacyPath := filepath.Join(t.TempDir(), "rollout-legacy.jsonl")
	legacyData := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"codex-legacy-1","cwd":` + mustJSON(projDir) + `}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Run legacy codex check"}]}}`,
		`{"type":"response_item","payload":{"type":"custom_tool_call","call_id":"p1","name":"apply_patch","input":"*** Begin Patch\n*** Update File: pkg/legacy.go\n*** End Patch"}}`,
		`{"type":"response_item","payload":{"type":"function_call","call_id":"c1","name":"shell_command","arguments":"{\"command\":\"go build ./...\"}"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"Exit code: 2\nbuild failed"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Legacy build failed with exit 2."}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(legacyPath, []byte(legacyData), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyParsed, err := parseCodexSession(legacyPath, "")
	if err != nil {
		t.Fatal(err)
	}
	if legacyParsed.Telemetry.TotalCommands != 1 || legacyParsed.Telemetry.TotalCommandErrors != 1 || legacyParsed.Telemetry.TotalEdits != 1 {
		t.Fatalf("legacy codex fallback missed fields: %+v", legacyParsed.Telemetry)
	}
}

func TestObserverExplicitHostNeverCrossBindsAndUnsupportedFailsClosed(t *testing.T) {
	projDir := t.TempDir()
	dataDir := t.TempDir()
	agRoot := t.TempDir()
	emptyClaude := t.TempDir()
	emptyCodex := t.TempDir()

	s, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Seed an active Antigravity conversation in projDir.
	seedTestAntigravitySession(t, agRoot, "cid-ag-only", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"AGY session in shared repo"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Working","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
		`{"step_index":3,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nERR_1"}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","content":"Retry","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
		`{"step_index":5,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nERR_2"}`,
		`{"step_index":6,"type":"PLANNER_RESPONSE","content":"Retry 3","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
		`{"step_index":7,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nERR_3"}`,
	})

	// 1. Unsupported explicit host must fail closed: zero polling, zero locate, zero writes!
	obsUnsupported := NewObserver(s, ObserverConfig{
		CWD:            projDir,
		Host:           "cursor",
		AntigravityDir: agRoot,
	})
	obsUnsupported.Start(context.Background())
	obsUnsupported.PollOnce(context.Background())
	stU := obsUnsupported.StopAndFlush()
	if stU.PollTicks != 0 || stU.SavesAttempted != 0 || stU.ExitFlushRuns != 0 || stU.BoundSessionPath != "" {
		t.Fatalf("unsupported host must fail closed with zero activity, got %+v", stU)
	}

	// 2. Explicit claude-code observer must NOT cross-bind AGY transcript in same cwd.
	obsClaude := NewObserver(s, ObserverConfig{
		CWD:               projDir,
		Host:              HostClaudeCode,
		AntigravityDir:    agRoot,
		ClaudeProjectsDir: emptyClaude,
	})
	obsClaude.PollOnce(context.Background())
	stC := obsClaude.StopAndFlush()
	if stC.BoundSessionPath != "" || stC.SavesAttempted != 0 {
		t.Fatalf("claude-code observer cross-bound another host: %+v", stC)
	}

	// 3. Explicit codex observer must NOT cross-bind AGY transcript in same cwd.
	obsCodex := NewObserver(s, ObserverConfig{
		CWD:              projDir,
		Host:             HostCodex,
		AntigravityDir:   agRoot,
		CodexSessionsDir: emptyCodex,
	})
	obsCodex.PollOnce(context.Background())
	stX := obsCodex.StopAndFlush()
	if stX.BoundSessionPath != "" || stX.SavesAttempted != 0 {
		t.Fatalf("codex observer cross-bound another host: %+v", stX)
	}
}

func TestPluginDirDetectionGuardAndAntigravityFallback(t *testing.T) {
	// 1. Cross-platform plugin directory detection (Unix + Windows + env vars).
	for _, p := range []string{
		"/home/alice/.gemini/config/plugins/recalldock",
		`C:\Users\alice\.gemini\config\plugins\recalldock`,
		"/home/alice/.claude/plugins/cache/recalldock-local/recalldock/0.3.26",
		`C:\Users\alice\.claude\plugins\cache\recalldock`,
	} {
		if !IsPluginInstallDir(p) {
			t.Fatalf("expected IsPluginInstallDir(%q) == true", p)
		}
	}
	projDir := t.TempDir()
	if IsPluginInstallDir(projDir) {
		t.Fatalf("normal temp workspace %q misclassified as plugin dir", projDir)
	}

	t.Setenv("PLUGIN_ROOT", "/tmp/custom-plugin-root")
	if !IsPluginInstallDir("/tmp/custom-plugin-root") || !IsPluginInstallDir("/tmp/custom-plugin-root/subdir") {
		t.Fatalf("PLUGIN_ROOT env detection failed")
	}

	// 2. Hard floor: CaptureAndSave refuses auto-snapshot into any plugin install directory.
	dataDir := t.TempDir()
	pluginDir := filepath.Join(t.TempDir(), ".gemini", "config", "plugins", "recalldock")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, _, err := CaptureAndSave(context.Background(), s, CaptureOptions{
		CWD:           pluginDir,
		Host:          HostAntigravity,
		TriggerReason: "heartbeat",
	}); err == nil {
		t.Fatalf("expected CaptureAndSave to refuse auto-snapshot to plugin dir")
	}

	// 3. Antigravity cross-platform fallback resolves active session & writes under real workspace_uris[0].
	agRoot := t.TempDir()
	now := time.Now()
	fallbackLog := seedTestAntigravitySession(t, agRoot, "cid-fallback-active", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Fallback workspace test"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Done step 1","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
		`{"step_index":3,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nFAIL_1"}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","content":"Done step 2","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
		`{"step_index":5,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nFAIL_2"}`,
		`{"step_index":6,"type":"PLANNER_RESPONSE","content":"Done step 3","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
		`{"step_index":7,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nFAIL_3"}`,
	})
	_ = os.Chtimes(fallbackLog, now.Add(time.Second), now.Add(time.Second))
	// Seed an older/killed conversation and a subagent conversation that MUST be ignored.
	agDB, err := sql.Open("sqlite", filepath.Join(agRoot, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	urisOther, _ := json.Marshal([]string{"file://" + filepath.ToSlash(t.TempDir())})
	_, _ = agDB.Exec(`INSERT INTO conversation_summaries VALUES(?,?,?,?,?,?,1)`,
		"cid-killed", "Killed", string(urisOther), 5, now.Add(time.Minute).UTC().Format(time.RFC3339Nano), "")
	_, _ = agDB.Exec(`INSERT INTO conversation_summaries VALUES(?,?,?,?,?,?,0)`,
		"cid-subagent", "Sub", string(urisOther), 5, now.Add(time.Minute).UTC().Format(time.RFC3339Nano), "cid-fallback-active")
	agDB.Close()

	obs := NewObserver(s, ObserverConfig{
		CWD:                            "",
		Host:                           HostAntigravity,
		AntigravityDir:                 agRoot,
		AllowActiveAntigravityFallback: true,
		AnomalyThreshold:               0.45,
		Now:                            func() time.Time { return now },
	})
	obs.PollOnce(context.Background())
	st := obs.StopAndFlush()
	if st.SavesSucceeded == 0 {
		t.Fatalf("expected fallback observer to save snapshot under real workspace, got %+v", st)
	}

	// Snapshot must be stored under projDir, NOT pluginDir!
	ds, err := s.ReadDeterministicSnapshot(context.Background(), projDir, "")
	if err != nil || ds == nil {
		t.Fatalf("expected snapshot stored under real workspace %q, got err=%v ds=%+v", projDir, err, ds)
	}
	if ds.Host != HostAntigravity || ds.HostSessionID != "cid-fallback-active" {
		t.Fatalf("unexpected fallback snapshot metadata: %+v", ds)
	}
}

func TestRenderParseWarningsStrictBudget(t *testing.T) {
	ps := &ParsedSession{
		Host:          HostDSH,
		SessionID:     "sess-warn",
		OriginalGoal:  "Verify parse warnings rendering under strict budget",
		ParseWarnings: []string{"decompressed stream reached 64MiB safety cap", "skipped oversized dsh event line"},
	}
	card := SnapshotCard{
		Kind:       KindDeterministicSnapshot,
		Host:       HostDSH,
		CWD:        "/tmp/demo",
		SessionID:  "sess-warn",
		CapturedAt: "2026-12-04T10:00:00Z",
		MaxChars:   600,
	}
	san := newSanitizer(context.Background(), CaptureOptions{}.PrivacyOpts)
	renderSnapshotCard(&card, ps, "", san)

	if utf8.RuneCountInString(card.Rendered) > 600 || card.CharCount > 600 {
		t.Fatalf("rendered card exceeded 600 rune cap: chars=%d", card.CharCount)
	}
	if card.SectionStatus["parse_warnings"] == "" || len(card.ParseWarnings) != 2 {
		t.Fatalf("expected parse_warnings in section_status and card, got status=%v warnings=%v",
			card.SectionStatus, card.ParseWarnings)
	}
	if !strings.Contains(card.Rendered, "Parse note:") {
		t.Fatalf("expected Parse note in rendered card:\n%s", card.Rendered)
	}
}

func seedTestAntigravitySession(t *testing.T, agRoot, cid, projDir string, lines []string) string {
	t.Helper()
	if err := os.MkdirAll(agRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	agDB, err := sql.Open("sqlite", filepath.Join(agRoot, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = agDB.Exec(`CREATE TABLE IF NOT EXISTS conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		title TEXT NOT NULL DEFAULT '',
		workspace_uris TEXT NOT NULL,
		step_count INTEGER NOT NULL DEFAULT 0,
		last_modified_time TEXT NOT NULL,
		parent_conversation_id TEXT NOT NULL DEFAULT '',
		killed INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		agDB.Close()
		t.Fatal(err)
	}
	urisJSON, _ := json.Marshal([]string{"file://" + filepath.ToSlash(projDir)})
	_, err = agDB.Exec(`INSERT OR REPLACE INTO conversation_summaries VALUES(?,?,?,?,?,?,0)`,
		cid, "Test Session", string(urisJSON), len(lines), time.Now().UTC().Format(time.RFC3339Nano), "")
	agDB.Close()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(agRoot, "brain", cid, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return logPath
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
