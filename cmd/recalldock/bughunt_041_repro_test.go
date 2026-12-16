package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/store"
)

func unescapeMakeShellBlock(lines []string) string {
	var b strings.Builder
	for _, raw := range lines {
		line := strings.TrimPrefix(raw, "\t")
		line = strings.TrimPrefix(line, "@")
		line = strings.ReplaceAll(line, "$$", "$")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func filteredEnvWithout(keys ...string) []string {
	drop := make(map[string]bool, len(keys))
	for _, k := range keys {
		drop[k] = true
	}
	var out []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if drop[name] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// BUG-05: ai-flow.py --runner manual invokes wl-copy with capture_output=True.
// Real wl-copy forks a background daemon that inherits stdout/stderr, causing
// subprocess.run(..., capture_output=True, timeout=20) to hang and archive the
// newly created flow as failed.
func TestBug05_AIFlowManualRunnerDoesNotHangOnWlCopy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Wayland wl-copy test is POSIX-only")
	}
	aiFlow := filepath.Join(repoRootFromCaller(t), "tools", "ai-flow.py")
	if _, err := os.Stat(aiFlow); errors.Is(err, os.ErrNotExist) {
		t.Skip("private ai-flow script not present")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}

	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	work := filepath.Join(base, "work")
	fakebin := filepath.Join(base, "bin")
	home := filepath.Join(base, "home")
	for _, d := range []string{filepath.Join(repo, "tools"), work, fakebin, home} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	runGit("init", "-q", "-b", "main")
	runGit("config", "user.name", "Bug05 Test")
	runGit("config", "user.email", "bug05@example.invalid")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runnersJSON := `{"format":1,"defaults":{"planner":"manual","builder":"manual","reviewer":"manual"},"runners":{"manual":{"type":"manual","clipboard":"wl-copy"}}}`
	if err := os.WriteFile(filepath.Join(repo, "tools", "ai_flow_runners.json"), []byte(runnersJSON), 0600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md", "tools/ai_flow_runners.json")
	runGit("commit", "-q", "-m", "fixture")

	// Simulate real wl-copy: read stdin, fork a child that keeps stdout/stderr
	// open (like Wayland clipboard server), and exit 0 immediately.
	wlCopy := filepath.Join(fakebin, "wl-copy")
	wlCopyBody := "#!/bin/sh\ncat >/dev/null\npython3 -I -B -c 'import time; time.sleep(5)' &\nexit 0\n"
	if err := os.WriteFile(wlCopy, []byte(wlCopyBody), 0700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "-I", "-B", aiFlow,
		"--repo", repo, "--work-root", work,
		"new", "fix", "repro wl-copy hang", "--runner", "manual",
	)
	cmd.Dir = repo
	env := filteredEnvWithout("RECALLDOCK_FLOW_DISABLE_CLIPBOARD", "HOME", "PATH")
	env = append(env,
		"HOME="+home,
		"PATH="+fakebin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"RECALLDOCK_FLOW_DISABLE_MEMORY=1",
	)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ai-flow new --runner manual failed/hung with wl-copy: %v\noutput:\n%s", err, string(out))
	}
	if _, statErr := os.Stat(filepath.Join(work, "_archive-flows")); statErr == nil {
		t.Fatalf("flow was archived as failed despite valid manual setup:\n%s", string(out))
	}
}

// BUG-06: After ai-flow hits budget_exceeded, raising the budget limits and
// running build again must resume rather than being permanently rejected with
// "build is not valid from phase budget_exceeded".
func TestBug06_AIFlowCanResumeFromBudgetExceeded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ai-flow POSIX fake-cli/Makefile test is POSIX-only")
	}
	aiFlow := filepath.Join(repoRootFromCaller(t), "tools", "ai-flow.py")
	if _, err := os.Stat(aiFlow); errors.Is(err, os.ErrNotExist) {
		t.Skip("private ai-flow script not present")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}

	pyScript := `
import importlib.util, json, os, subprocess, sys
from pathlib import Path

script = Path(sys.argv[1])
base = Path(sys.argv[2])
spec = importlib.util.spec_from_file_location('ai_flow', script)
af = importlib.util.module_from_spec(spec)
spec.loader.exec_module(af)

repo = base / 'repo'
work = base / 'work'
fakebin = base / 'bin'
home = base / 'home'
for d in (repo, work, fakebin, home):
    d.mkdir(parents=True, exist_ok=True)

def git(*args):
    subprocess.run(['git', *args], cwd=repo, check=True, capture_output=True, text=True)

git('init', '-q', '-b', 'main')
git('config', 'user.name', 'Bug06 Test')
git('config', 'user.email', 'bug06@example.invalid')
(repo / 'README.md').write_text('fixture\n', encoding='utf-8')
(repo / 'Makefile').write_text(
    'gate-fast:\n\t@test -f .gate-ok\ngate-full:\n\t@true\nexport-dry:\n\t@true\n',
    encoding='utf-8',
)
git('add', 'README.md', 'Makefile')
git('commit', '-q', '-m', 'fixture')

fake_cli = fakebin / 'fake-cli'
fake_cli.write_text('#!/bin/sh\nif [ "$1" = "ro" ]; then\n  echo APPROVE\nelse\n  echo OK\nfi\n', encoding='utf-8')
fake_cli.chmod(0o755)

cfg_path = base / 'runners.json'
cfg_path.write_text(json.dumps({
    'format': 1,
    'defaults': {'planner': 'manual', 'builder': 'fake', 'reviewer': 'fake'},
    'runners': {
        'manual': {'type': 'manual'},
        'fake': {
            'type': 'cli', 'command': 'fake-cli', 'prompt_via': 'stdin',
            'readonly_args': ['ro'], 'readwrite_args': ['rw'],
        },
    },
}), encoding='utf-8')

env = {
    **os.environ,
    'HOME': str(home),
    'PATH': str(fakebin) + os.pathsep + os.environ.get('PATH', ''),
    'RECALLDOCK_FLOW_DISABLE_MEMORY': '1',
    'RECALLDOCK_FLOW_DISABLE_CLIPBOARD': '1',
    'RECALLDOCK_FLOW_MAX_RUNNER_CALLS': '1',
}
ctrl = af.FlowController(repo_root=repo, work_root=work, config_path=cfg_path, env=env)
created = ctrl.new('feat', 'repro budget resume', 'manual')
flow_id = created['id']

try:
    ctrl.build(flow_id, runner='fake')
    raise SystemExit('expected first build to hit budget_exceeded')
except af.FlowError as exc:
    if 'Budget exceeded' not in str(exc):
        raise

state = ctrl.load_state(flow_id)
if state['phase'] != 'budget_exceeded':
    raise SystemExit(f"expected phase budget_exceeded, got {state['phase']!r}")

# Reviewing from budget_exceeded before gates pass must be rejected even with a higher budget.
env_high = {
    **env,
    'RECALLDOCK_FLOW_MAX_RUNNER_CALLS': '10',
    'RECALLDOCK_FLOW_MAX_TOKENS': '1000000',
    'RECALLDOCK_FLOW_MAX_COST_USD': '100',
}
ctrl_early_review = af.FlowController(repo_root=repo, work_root=work, config_path=cfg_path, env=env_high)
try:
    ctrl_early_review.review(flow_id, runner='fake')
    raise SystemExit('expected review before gates pass to be rejected')
except af.FlowError as exc:
    if 'before gates pass' not in str(exc):
        raise SystemExit(f'unexpected error for early review: {exc}')
if ctrl_early_review.load_state(flow_id)['phase'] != 'budget_exceeded':
    raise SystemExit('early review rejection must not alter budget_exceeded phase')

# Raise budget and let gates pass, then resume build.
(Path(state['worktree']) / '.gate-ok').write_text('ok\n', encoding='utf-8')
ctrl2 = af.FlowController(repo_root=repo, work_root=work, config_path=cfg_path, env=env_high)
resumed = ctrl2.build(flow_id, runner='fake')
if resumed['phase'] != 'gate_passed':
    raise SystemExit(f"expected gate_passed after budget resume, got {resumed['phase']!r}")

# Trigger budget_exceeded during review, then raise budget and resume review to approved.
env_tight_review = {
    **env_high,
    'RECALLDOCK_FLOW_MAX_RUNNER_CALLS': str(resumed['budget']['runner_calls']),
}
ctrl3 = af.FlowController(repo_root=repo, work_root=work, config_path=cfg_path, env=env_tight_review)
try:
    ctrl3.review(flow_id, runner='fake')
    raise SystemExit('expected review under tight call cap to hit budget_exceeded')
except af.FlowError as exc:
    if 'Budget exceeded' not in str(exc):
        raise
review_paused = ctrl3.load_state(flow_id)
if review_paused['phase'] != 'budget_exceeded' or review_paused.get('budget_exceeded_stage') != 'review':
    raise SystemExit(f"unexpected review pause state: phase={review_paused['phase']!r} stage={review_paused.get('budget_exceeded_stage')!r}")

env_resume_review = {**env_high, 'RECALLDOCK_FLOW_MAX_RUNNER_CALLS': '20'}
ctrl4 = af.FlowController(repo_root=repo, work_root=work, config_path=cfg_path, env=env_resume_review)
reviewed = ctrl4.review(flow_id, runner='fake')
if reviewed['phase'] != 'approved':
    raise SystemExit(f"expected approved after review budget resume, got {reviewed['phase']!r}")
`
	cmd := exec.Command("python3", "-I", "-B", "-c", pyScript, aiFlow, t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("resuming ai-flow from budget_exceeded failed: %v\noutput:\n%s", err, string(out))
	}
}

// BUG-07: Makefile gate-fast must not HARD BLOCK when tools/test_ai_flow.py is
// absent in a public export where tools/ai-flow.py itself does not exist. It
// should still HARD BLOCK when tools/ai-flow.py exists without its tests.
func TestBug07_MakefileGateFastSkipsPrivateAIFlowTestsWhenAbsent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Makefile bash snippet test is POSIX-only")
	}
	makefilePath := filepath.Join(repoRootFromCaller(t), "Makefile")
	raw, err := os.ReadFile(makefilePath)
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	lines := strings.Split(string(raw), "\n")
	start := -1
	for i, line := range lines {
		if strings.Contains(line, "==> private AI flow tests") {
			start = i + 1
			break
		}
	}
	if start < 0 {
		t.Fatal("could not find '==> private AI flow tests' block in Makefile")
	}
	var block []string
	for i := start; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "" || !strings.HasPrefix(lines[i], "\t") {
			break
		}
		block = append(block, lines[i])
	}
	if len(block) == 0 {
		t.Fatal("empty private AI flow tests block in Makefile")
	}
	script := unescapeMakeShellBlock(block)

	t.Run("public_export_without_ai_flow_skips_cleanly", func(t *testing.T) {
		dir := t.TempDir()
		cmd := exec.Command("bash", "-eu", "-o", "pipefail", "-c", script)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("gate-fast private AI flow check blocked public export (no tools/ai-flow.py): %v\noutput:\n%s", err, string(out))
		}
	})

	t.Run("private_repo_with_ai_flow_missing_tests_still_hard_blocks", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "tools"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "tools", "ai-flow.py"), []byte("# private\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-eu", "-o", "pipefail", "-c", script)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected HARD BLOCK when tools/ai-flow.py exists without tools/test_ai_flow.py; output:\n%s", string(out))
		}
	})
}

// BUG-08: In non-JSON text mode, `search` with --include-stale, --trace, or
// --explain-empty must preserve the memory body snippet (not degenerate to a
// duplicate L0 title) and render trace / explain-empty diagnostic info.
func TestBug08_CLISearchTextModePreservesContentAndShowsDiagnostics(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("RECALLDOCK_DATA_DIR", dataDir)
	cfg, err := store.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.CreateSession("bug08-ses", "bughunt", dataDir); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	bodySnippet := "RS256 签发短期令牌"
	if _, err := s.AddObservation(store.AddObservationParams{
		SessionID:   "bug08-ses",
		Project:     "bughunt",
		Scope:       "project",
		Type:        "architecture",
		MemoryClass: store.MemoryClassProject,
		Title:       "JWT 认证约定",
		Content:     "后端接口统一使用 " + bodySnippet + "，刷新令牌存 HttpOnly Cookie。",
	}); err != nil {
		t.Fatalf("AddObservation: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	runSearch := func(t *testing.T, args ...string) string {
		t.Helper()
		withArgs(t, append([]string{"recalldock", "search"}, args...)...)
		stubExitWithPanic(t)
		stdout, stderr, recovered := captureOutputAndRecover(t, func() {
			c, err := store.DefaultConfig()
			if err != nil {
				t.Fatalf("DefaultConfig: %v", err)
			}
			c.DataDir = dataDir
			c.RequireExisting = true
			cmdSearch(c)
		})
		if recovered != nil || stderr != "" {
			t.Fatalf("cmdSearch(%v) failed: panic=%v stderr=%q stdout=%q", args, recovered, stderr, stdout)
		}
		return stdout
	}

	t.Run("include_stale_preserves_content_body", func(t *testing.T) {
		out := runSearch(t, "RS256", "--project", "bughunt", "--include-stale")
		if !strings.Contains(out, bodySnippet) {
			t.Fatalf("--include-stale degenerated text output (missing body %q):\n%s", bodySnippet, out)
		}
	})

	t.Run("trace_preserves_body_and_prints_trace_info", func(t *testing.T) {
		out := runSearch(t, "RS256", "--project", "bughunt", "--trace")
		if !strings.Contains(out, bodySnippet) {
			t.Fatalf("--trace degenerated text output (missing body %q):\n%s", bodySnippet, out)
		}
		lower := strings.ToLower(out)
		if !strings.Contains(lower, "trace") && !strings.Contains(lower, "flat_recall") && !strings.Contains(lower, "strategy") {
			t.Fatalf("--trace printed no trace diagnostics in text mode:\n%s", out)
		}
	})

	t.Run("explain_empty_prints_diagnostic_info", func(t *testing.T) {
		out := runSearch(t, "不存在的词xyz", "--project", "bughunt", "--explain-empty")
		lower := strings.ToLower(out)
		if !strings.Contains(lower, "no_match") && !strings.Contains(lower, "reason") && !strings.Contains(lower, "explain") {
			t.Fatalf("--explain-empty printed no empty explanation in text mode:\n%s", out)
		}
	})
}

// BUG-09: `gateway serve` must report the CLI build version in MCP
// initialize.result.serverInfo.version instead of hardcoded "1".
func TestBug09_GatewayServeReportsBuildVersion(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("RECALLDOCK_DATA_DIR", dir)
	regPath := filepath.Join(dir, "gateway.json")

	oldVersion := version
	version = "0.4.1-repro"
	t.Cleanup(func() { version = oldVersion })

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = inR, outW
	t.Cleanup(func() {
		os.Stdin, os.Stdout = oldIn, oldOut
		_ = inR.Close()
		_ = outR.Close()
	})

	initReq := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"repro","version":"1"}}}` + "\n"
	if _, err := io.WriteString(inW, initReq); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- runGateway([]string{"serve", "--registry", regPath})
		_ = outW.Close()
	}()

	var outBuf bytes.Buffer
	if _, err := io.Copy(&outBuf, outR); err != nil {
		t.Fatal(err)
	}
	if err := <-runErrCh; err != nil {
		t.Fatalf("runGateway serve: %v", err)
	}

	var resp struct {
		Result struct {
			ServerInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	line := strings.TrimSpace(strings.Split(strings.TrimSpace(outBuf.String()), "\n")[0])
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("unmarshal initialize response %q: %v", line, err)
	}
	if resp.Result.ServerInfo.Version != "0.4.1-repro" {
		t.Fatalf("gateway serverInfo.version = %q, want %q", resp.Result.ServerInfo.Version, "0.4.1-repro")
	}
}

// BUG-10: Makefile gate-full uses `test "$(uname -s)" = "MINGW64_NT"*` which
// does literal comparison (no glob matching) and is always false on Windows
// Git Bash / MSYS2.
func TestBug10_MakefileGateFullWindowsDetectionMatchesMinGWAndMSYS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Makefile bash snippet test is POSIX-only")
	}
	makefilePath := filepath.Join(repoRootFromCaller(t), "Makefile")
	raw, err := os.ReadFile(makefilePath)
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	lines := strings.Split(string(raw), "\n")
	start := -1
	for i, line := range lines {
		if strings.Contains(line, "==> Windows native package verification") {
			start = i + 1
			break
		}
	}
	if start < 0 {
		t.Fatal("could not find '==> Windows native package verification' block in Makefile")
	}
	var block []string
	for i := start; i < len(lines); i++ {
		if strings.Contains(lines[i], "==> isolated smoke/eval regressions") {
			break
		}
		block = append(block, lines[i])
	}
	if len(block) == 0 {
		t.Fatal("empty Windows detection block in Makefile")
	}
	script := unescapeMakeShellBlock(block)

	for _, fakeUname := range []string{"MINGW64_NT-10.0-22631", "MSYS_NT-10.0-22631"} {
		t.Run(fakeUname, func(t *testing.T) {
			tmp := t.TempDir()
			fakebin := filepath.Join(tmp, "bin")
			if err := os.MkdirAll(fakebin, 0700); err != nil {
				t.Fatal(err)
			}
			unamePath := filepath.Join(fakebin, "uname")
			unameBody := "#!/bin/sh\necho '" + fakeUname + "'\n"
			if err := os.WriteFile(unamePath, []byte(unameBody), 0700); err != nil {
				t.Fatal(err)
			}
			skipsFile := filepath.Join(tmp, "skips.txt")
			fullScript := "skips_file=" + skipsFile + "\n: > \"$skips_file\"\n" + script
			cmd := exec.Command("bash", "-eu", "-o", "pipefail", "-c", fullScript)
			cmd.Dir = tmp
			env := filteredEnvWithout("PATH")
			env = append(env, "PATH="+fakebin+string(os.PathListSeparator)+os.Getenv("PATH"))
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err == nil || strings.Contains(string(out), "[GATE-SKIP:verify-windows]") {
				t.Fatalf("Windows uname %q was NOT matched by gate-full Windows check (err=%v):\n%s", fakeUname, err, string(out))
			}
		})
	}
}

// BUG-11: `work doctor` when operations.db has not been initialized yet must
// return a clean semantic error instead of leaking raw Go os.Lstat path errors.
func TestBug11_WorkDoctorMissingOperationsDBDoesNotLeakLstat(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("RECALLDOCK_DATA_DIR", dir)
	err := runWork([]string{"doctor"})
	if err == nil {
		t.Fatal("expected error for uninitialized operations.db, got nil")
	}
	msg := err.Error()
	if strings.Contains(msg, "lstat ") || strings.Contains(msg, "no such file or directory") {
		t.Fatalf("work doctor leaked raw OS lstat error: %q", msg)
	}
}

// BUG-12 (items 1, 2, 3-gateway, 4): CLI help consistency, gateway JSON schema
// error field identification, and non-null empty stale_grants JSON array.
func TestBug12_CLIHelpAndGatewayDoctorAndJSONErrors(t *testing.T) {
	t.Run("gateway_help_lists_scan", func(t *testing.T) {
		stdout, stderr := captureOutput(t, func() {
			if !handleHelpCommand([]string{"gateway", "--help"}) {
				t.Fatal("handleHelpCommand did not handle gateway --help")
			}
		})
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
		if !strings.Contains(stdout, "scan") {
			t.Fatalf("gateway --help does not list scan:\n%s", stdout)
		}
	})

	t.Run("search_help_and_usage_list_raw_fts_and_match_flags", func(t *testing.T) {
		stdout, stderr := captureOutput(t, func() {
			if !handleHelpCommand([]string{"search", "--help"}) {
				t.Fatal("handleHelpCommand did not handle search --help")
			}
		})
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
		if !strings.Contains(stdout, "--raw-fts") {
			t.Fatalf("search --help does not list --raw-fts:\n%s", stdout)
		}

		withArgs(t, "recalldock", "search")
		stubExitWithPanic(t)
		_, usageStderr, _ := captureOutputAndRecover(t, func() {
			c, _ := store.DefaultConfig()
			cmdSearch(c)
		})
		for _, flag := range []string{"--raw-fts", "--all", "--match-mode", "--profile"} {
			if !strings.Contains(usageStderr, flag) {
				t.Fatalf("no-arg search usage missing %s:\n%s", flag, usageStderr)
			}
		}
	})

	t.Run("gateway_add_unknown_field_reports_field_name", func(t *testing.T) {
		dir := t.TempDir()
		reg := filepath.Join(dir, "gateway.json")
		badInput := filepath.Join(dir, "server.json")
		if err := os.WriteFile(badInput, []byte(`{"description":"bad","bogus_gateway_field":1}`), 0600); err != nil {
			t.Fatal(err)
		}
		err := runGateway([]string{"add", "--registry", reg, "--server", "bad", "--input", badInput})
		if err == nil {
			t.Fatal("expected error for unknown gateway JSON field, got nil")
		}
		if !strings.Contains(err.Error(), "bogus_gateway_field") {
			t.Fatalf("gateway add error %q does not identify offending field \"bogus_gateway_field\"", err.Error())
		}
	})

	t.Run("gateway_doctor_empty_stale_grants_is_json_array", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("RECALLDOCK_DATA_DIR", dir)
		reg := filepath.Join(dir, "gateway.json")
		stdout, stderr := captureOutput(t, func() {
			if err := runGateway([]string{"doctor", "--registry", reg}); err != nil {
				t.Fatalf("runGateway doctor: %v", err)
			}
		})
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
		if strings.Contains(stdout, `"stale_grants":null`) || strings.Contains(stdout, `"stale_grants": null`) {
			t.Fatalf("gateway doctor returned null instead of [] for empty stale_grants: %s", stdout)
		}
		if !strings.Contains(stdout, `"stale_grants":[]`) {
			t.Fatalf("gateway doctor did not return empty JSON array for stale_grants: %s", stdout)
		}
	})
}

// BUG-13 (manifest drift): All native host plugin manifests under
// integrations/host-plugins must agree on a single version instead of drifting
// across 0.1.0 and 0.3.21.
func TestBug13_HostPluginManifestsVersionsAligned(t *testing.T) {
	root := repoRootFromCaller(t)
	readVersion := func(rel string, marketplace bool) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if marketplace {
			var doc struct {
				Plugins []struct {
					Version string `json:"version"`
				} `json:"plugins"`
			}
			if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Plugins) == 0 {
				t.Fatalf("parse marketplace %s: %v", rel, err)
			}
			return doc.Plugins[0].Version
		}
		var doc struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("parse plugin %s: %v", rel, err)
		}
		return doc.Version
	}

	versions := map[string]string{
		"integrations/host-plugins/plugins/claude-code/.claude-plugin/plugin.json": readVersion("integrations/host-plugins/plugins/claude-code/.claude-plugin/plugin.json", false),
		"integrations/host-plugins/plugins/codex/.codex-plugin/plugin.json":        readVersion("integrations/host-plugins/plugins/codex/.codex-plugin/plugin.json", false),
		"integrations/host-plugins/plugins/antigravity/plugin.json":                readVersion("integrations/host-plugins/plugins/antigravity/plugin.json", false),
		"integrations/host-plugins/.claude-plugin/marketplace.json":                readVersion("integrations/host-plugins/.claude-plugin/marketplace.json", true),
	}
	var baseline string
	for path, ver := range versions {
		if strings.TrimSpace(ver) == "" {
			t.Fatalf("%s has empty version", path)
		}
		if baseline == "" {
			baseline = ver
			continue
		}
		if ver != baseline {
			t.Fatalf("host plugin manifest versions are out of sync: %v", versions)
		}
	}
}
