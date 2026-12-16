package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"recalldock.local/recalldock/internal/guard"
	"recalldock.local/recalldock/internal/store"
)

func encodeDSHDirForTest(absPath string) string {
	slashed := filepath.ToSlash(filepath.Clean(absPath))
	var b strings.Builder
	b.WriteByte('-')
	for _, r := range slashed {
		switch {
		case r == '/':
			b.WriteByte('-')
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-':
			b.WriteRune(r)
		default:
			fmt.Fprintf(&b, "~%04x", r)
		}
	}
	b.WriteString("--")
	return b.String()
}

func readManifestBaselineVersion(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRootFromCaller(t), "integrations", "host-plugins", "plugins", "antigravity", "plugin.json"))
	if err != nil {
		t.Fatalf("read plugin.json: %v", err)
	}
	var doc struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || strings.TrimSpace(doc.Version) == "" {
		t.Fatalf("parse plugin.json version: %v (%s)", err, string(raw))
	}
	return strings.TrimSpace(doc.Version)
}

var (
	semverTripleRe = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)`)
	cleanSemverRe  = regexp.MustCompile(`^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$`)
)

func parseSemverTriple(v string) (major, minor, patch int, ok bool) {
	m := semverTripleRe.FindStringSubmatch(strings.TrimSpace(v))
	if len(m) != 4 {
		return 0, 0, 0, false
	}
	major, _ = strconv.Atoi(m[1])
	minor, _ = strconv.Atoi(m[2])
	patch, _ = strconv.Atoi(m[3])
	return major, minor, patch, true
}

func compareSemverTriple(aMaj, aMin, aPat, bMaj, bMin, bPat int) int {
	if aMaj != bMaj {
		if aMaj < bMaj {
			return -1
		}
		return 1
	}
	if aMin != bMin {
		if aMin < bMin {
			return -1
		}
		return 1
	}
	if aPat != bPat {
		if aPat < bPat {
			return -1
		}
		return 1
	}
	return 0
}

// B2-01 (CLI): `work capture --cwd <dir>` must not be hijacked by an ancestor
// DSH session under ~/.dsh/sessions/, and `work read --root <dir>` must surface
// the captured snapshot under the requested cwd.
func TestB2_01_WorkCaptureCLIRespectsExplicitCWDWithAncestorDSHSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	ancestor := t.TempDir()
	cwd := filepath.Join(ancestor, "explicit-subproj")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	t.Setenv("RECALLDOCK_DATA_DIR", dataDir)

	// Seed an ancestor DSH session directory matching `ancestor`, analogous to
	// `~/.dsh/sessions/--tmp--/` on a developer machine.
	ancestorResolved := ancestor
	if resolved, err := filepath.EvalSymlinks(ancestor); err == nil {
		ancestorResolved = resolved
	}
	sid := "ancestor-dsh-cli-repro"
	dshSessDir := filepath.Join(home, ".dsh", "sessions", encodeDSHDirForTest(ancestorResolved), sid)
	if err := os.MkdirAll(dshSessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	header, _ := json.Marshal(map[string]any{
		"type":            "session",
		"id":              sid,
		"cwd":             ancestorResolved,
		"delegationDepth": 0,
	})
	sessFile := filepath.Join(dshSessDir, "session.v4.jsonl.zstd")
	sf, err := os.Create(sessFile)
	if err != nil {
		t.Fatal(err)
	}
	zw, err := zstd.NewWriter(sf)
	if err != nil {
		sf.Close()
		t.Fatal(err)
	}
	if _, err := zw.Write(append(header, '\n')); err != nil {
		zw.Close()
		sf.Close()
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		sf.Close()
		t.Fatal(err)
	}
	if err := sf.Close(); err != nil {
		t.Fatal(err)
	}

	out, err := workRecoveryCall(t, "capture", "--cwd", cwd, "--lane", "snap-lane", "--host", "auto", "--max-chars", "1500", "--json")
	if err != nil {
		t.Fatalf("work capture failed: %v", err)
	}
	var res struct {
		Snapshot struct {
			CWD string `json:"cwd"`
		} `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, out)
	}
	wantCWD := cwd
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		wantCWD = resolved
	}
	if filepath.Clean(res.Snapshot.CWD) != filepath.Clean(wantCWD) {
		t.Fatalf("work capture --cwd was hijacked: got snapshot.cwd=%q, want %q (ancestor=%q)", res.Snapshot.CWD, wantCWD, ancestorResolved)
	}

	readOut, err := workRecoveryCall(t, "read", "--root", cwd, "--lane", "snap-lane", "--mode", "l2")
	if err != nil {
		t.Fatalf("work read --root %q after capture failed: %v", cwd, err)
	}
	if !strings.Contains(readOut, `"deterministic_snapshot"`) {
		t.Fatalf("work read did not surface deterministic_snapshot:\n%s", readOut)
	}
}

// B2-04: Read-only diagnostic command `gateway doctor` must not silently create
// operations.db in an empty data directory.
func TestB2_04_GatewayDoctorIsReadOnlyAndDoesNotCreateOperationsDB(t *testing.T) {
	home := t.TempDir()
	dataDir := filepath.Join(home, "rd-data")
	reg := filepath.Join(dataDir, "gateway.json")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("RECALLDOCK_DATA_DIR", dataDir)
	t.Setenv("RECALLDOCK_GATEWAY_REGISTRY", reg)

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	stdout, stderr := captureOutput(t, func() {
		if err := runGateway([]string{"doctor", "--registry", reg}); err != nil {
			t.Fatalf("gateway doctor failed: %v", err)
		}
	})
	if stderr != "" {
		t.Fatalf("unexpected stderr: %q", stderr)
	}
	if !strings.Contains(stdout, `"stale_grants":[]`) {
		t.Fatalf("unexpected gateway doctor output: %s", stdout)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "operations.db")); !os.IsNotExist(err) {
		t.Fatalf("read-only gateway doctor created operations.db in empty dataDir (stat err=%v)", err)
	}
}

// B2-05: When operations.db has not been initialized yet, read-only work
// subcommands (read, history, status, export-ledger) must exit non-zero with a
// clean "operations database is not initialized" semantic error instead of
// leaking raw Go os.Lstat path errors.
func TestB2_05_WorkReadOnlySubcommandsMissingOperationsDBDoNotLeakLstat(t *testing.T) {
	root := t.TempDir()
	cases := []struct {
		name string
		args []string
	}{
		{name: "read", args: []string{"read", "--root", root, "--lane", "main"}},
		{name: "history", args: []string{"history", "--root", root, "--lane", "main"}},
		{name: "status", args: []string{"status", "--root", root, "--lane", "main"}},
		{name: "export-ledger", args: []string{"export-ledger", "--root", root, "--lane", "main", "--output", filepath.Join(t.TempDir(), "out.md")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			t.Setenv("RECALLDOCK_DATA_DIR", dataDir)
			stubExitWithPanic(t)
			stdout, stderr, recovered := captureOutputAndRecover(t, func() {
				cmdWorklog(tc.args)
			})
			if recovered != exitCode(1) {
				t.Fatalf("work %s expected exit code 1 when operations.db is missing, got recovered=%v stdout=%q stderr=%q", tc.name, recovered, stdout, stderr)
			}
			if stdout != "" {
				t.Fatalf("work %s wrote unexpected stdout on error: %q", tc.name, stdout)
			}
			trimmed := strings.TrimSpace(stderr)
			if !strings.HasPrefix(trimmed, "recalldock:") {
				t.Fatalf("work %s stderr did not use \"recalldock:\" prefix: %q", tc.name, stderr)
			}
			if !strings.Contains(trimmed, "operations database is not initialized") {
				t.Fatalf("work %s expected \"operations database is not initialized\" semantic error, got %q", tc.name, stderr)
			}
			msg := strings.ToLower(stderr)
			if strings.Contains(msg, "lstat ") || strings.Contains(msg, "no such file or directory") || strings.Contains(msg, "cannot find the file") {
				t.Fatalf("work %s leaked raw OS stat error: %q", tc.name, stderr)
			}
			if _, statErr := os.Stat(filepath.Join(dataDir, "operations.db")); !os.IsNotExist(statErr) {
				t.Fatalf("work %s created operations.db on missing DB (stat err=%v)", tc.name, statErr)
			}
		})
	}
}

// B2-06: `guards set` must accept the full module names printed by
// `doctor guards` (continuity_guard, privacy_guard, task_verifier, safe_retry)
// and reject unknown `--host` values instead of silently writing them.
func TestB2_06_GuardsSetAcceptsDoctorModuleNamesAndRejectsUnknownHost(t *testing.T) {
	t.Run("accepts_doctor_guards_module_names", func(t *testing.T) {
		dataDir := t.TempDir()
		root := t.TempDir()
		cfg := store.Config{DataDir: dataDir}
		cases := [][]string{
			{"privacy_guard", "strict"},
			{"continuity_guard", "warn"},
			{"task_verifier", "off"},
			{"safe_retry", "off"},
			{"privacy_guard", "strict", "--host", "codex"},
			{"continuity_guard", "warn", "--root", root},
			{"task_verifier", "on", "--host", "codex"},
			{"safe_retry", "on", "--root", root},
		}
		for _, args := range cases {
			stubExitWithPanic(t)
			_, stderr, recovered := captureOutputAndRecover(t, func() {
				cmdGuardsSet(cfg, args)
			})
			if recovered != nil || stderr != "" {
				t.Fatalf("guards set %v rejected doctor guards module name: panic=%v stderr=%q", args, recovered, stderr)
			}
		}
		fcfg, present, err := guard.LoadConfigFile(dataDir)
		if err != nil || !present {
			t.Fatalf("LoadConfigFile: present=%v err=%v", present, err)
		}
		if fcfg.Guards.Modules.Privacy.Mode != "strict" || fcfg.Guards.Modules.Continuity.Mode != "warn" {
			t.Fatalf("unexpected global guard config after alias sets: %+v", fcfg.Guards.Modules)
		}
	})

	t.Run("rejects_nonexistent_host", func(t *testing.T) {
		dataDir := t.TempDir()
		cfg := store.Config{DataDir: dataDir}
		stubExitWithPanic(t)
		_, stderr, recovered := captureOutputAndRecover(t, func() {
			cmdGuardsSet(cfg, []string{"privacy", "strict", "--host", "nonexistent-host"})
		})
		if recovered == nil {
			t.Fatalf("guards set accepted invalid --host nonexistent-host without exiting non-zero (stderr=%q)", stderr)
		}
		fcfg, _, err := guard.LoadConfigFile(dataDir)
		if err != nil {
			t.Fatalf("LoadConfigFile: %v", err)
		}
		if _, exists := fcfg.Guards.Hosts["nonexistent-host"]; exists {
			t.Fatalf("invalid host \"nonexistent-host\" was written to guards.json: %+v", fcfg.Guards.Hosts)
		}
	})
}

// B2-07: Plain `go build ./cmd/recalldock` from this checkout must not regress
// to a pre-0.4 VCS pseudo-version or +dirty build version; it must emit either
// exact "dev" or a clean semver >= current release baseline. Explicit -ldflags
// injection must still take precedence.
func TestB2_07_LocalGoBuildVersionDoesNotRegressBelowBaseline(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go binary unavailable")
	}
	repoRoot := repoRootFromCaller(t)
	baseline := readManifestBaselineVersion(t)
	baseMaj, baseMin, basePat, ok := parseSemverTriple(baseline)
	if !ok {
		t.Fatalf("invalid baseline semver %q", baseline)
	}

	binName := "recalldock"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}

	t.Run("plain_go_build_rejects_pseudo_and_dirty_regression", func(t *testing.T) {
		binPath := filepath.Join(t.TempDir(), binName)
		buildCmd := exec.Command("go", "build", "-o", binPath, "./cmd/recalldock")
		buildCmd.Dir = repoRoot
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("go build ./cmd/recalldock failed: %v\n%s", err, string(out))
		}

		verOut, err := exec.Command(binPath, "--version").CombinedOutput()
		if err != nil {
			t.Fatalf("recalldock --version failed: %v\n%s", err, string(verOut))
		}
		got := strings.TrimSpace(string(verOut))
		if !strings.HasPrefix(got, "recalldock ") {
			t.Fatalf("unexpected --version format: got %q, want prefix %q", got, "recalldock ")
		}
		verStr := strings.TrimPrefix(got, "recalldock ")
		if pseudoVersion.MatchString(verStr) || strings.HasSuffix(verStr, "+dirty") {
			t.Fatalf("plain go build leaked VCS pseudo-version or +dirty marker: got %q", got)
		}
		if verStr != "dev" {
			if !cleanSemverRe.MatchString(verStr) {
				t.Fatalf("plain go build emitted unexpected non-dev, non-semver version: got %q", got)
			}
			gotMaj, gotMin, gotPat, parsed := parseSemverTriple(verStr)
			if !parsed || compareSemverTriple(gotMaj, gotMin, gotPat, baseMaj, baseMin, basePat) < 0 {
				t.Fatalf("plain go build version regressed below baseline %s: got %q", baseline, got)
			}
		}
	})

	t.Run("explicit_ldflags_version_takes_precedence", func(t *testing.T) {
		binPath := filepath.Join(t.TempDir(), binName)
		buildCmd := exec.Command("go", "build", "-ldflags", "-X main.version=0.4.2-rc1", "-o", binPath, "./cmd/recalldock")
		buildCmd.Dir = repoRoot
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("go build with -ldflags failed: %v\n%s", err, string(out))
		}

		verOut, err := exec.Command(binPath, "--version").CombinedOutput()
		if err != nil {
			t.Fatalf("recalldock --version failed: %v\n%s", err, string(verOut))
		}
		got := strings.TrimSpace(string(verOut))
		if got != "recalldock 0.4.2-rc1" {
			t.Fatalf("ldflags version override failed: got %q, want %q", got, "recalldock 0.4.2-rc1")
		}
	})

	t.Run("pseudo_version_regex_covers_all_go_module_forms", func(t *testing.T) {
		for _, pseudo := range []string{
			"0.0.0-20261213161327-f5126c65a550",
			"0.3.31-0.20261213161327-f5126c65a550",
			"0.3.30-rc.1.0.20261213161327-f5126c65a550",
		} {
			if !pseudoVersion.MatchString(pseudo) {
				t.Fatalf("pseudoVersion did not match Go pseudo-version %q", pseudo)
			}
		}
		for _, release := range []string{"0.4.2", "0.4.2-rc1", "0.4.2-rc.1"} {
			if pseudoVersion.MatchString(release) {
				t.Fatalf("pseudoVersion falsely matched release version %q", release)
			}
		}
	})
}

// B2-09: CLI top-level help, projects synopsis, error prefix consistency,
// SQL/duplicate error leakage, setup prog name, and docs/INSTALLATION.md version.
func TestB2_09_CLIHelpErrorConsistencyAndInstallationDocVersion(t *testing.T) {
	t.Run("top_level_help_lists_guards", func(t *testing.T) {
		stdout, stderr := captureOutput(t, printUsage)
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
		if !strings.Contains(stdout, "\n  guards") {
			t.Fatalf("top-level recalldock --help does not list guards:\n%s", stdout)
		}
	})

	t.Run("projects_help_synopsis_lists_bindings_and_unbind", func(t *testing.T) {
		stdout, stderr := captureOutput(t, func() {
			if !handleHelpCommand([]string{"projects", "--help"}) {
				t.Fatal("handleHelpCommand did not handle projects --help")
			}
		})
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
		firstLine := strings.Split(stdout, "\n")[0]
		for _, sub := range []string{"bindings", "unbind"} {
			if !strings.Contains(firstLine, sub) {
				t.Fatalf("projects --help first-line synopsis missing %q: %q", sub, firstLine)
			}
		}
	})

	t.Run("error_prefix_uses_recalldock_consistently", func(t *testing.T) {
		cfg := store.Config{DataDir: t.TempDir()}

		t.Run("search_empty_query", func(t *testing.T) {
			stubExitWithPanic(t)
			withArgs(t, "recalldock", "search", "")
			_, stderr, recovered := captureOutputAndRecover(t, func() { cmdSearch(cfg) })
			if recovered == nil {
				t.Fatal("expected non-zero exit for empty search query")
			}
			if !strings.HasPrefix(strings.TrimSpace(stderr), "recalldock:") {
				t.Fatalf("search \"\" stderr did not use \"recalldock:\" prefix: %q", stderr)
			}
		})

		t.Run("delete_invalid_id", func(t *testing.T) {
			stubExitWithPanic(t)
			withArgs(t, "recalldock", "delete", "abc")
			_, stderr, recovered := captureOutputAndRecover(t, func() { cmdDeleteObservation(cfg) })
			if recovered == nil {
				t.Fatal("expected non-zero exit for invalid delete id")
			}
			if !strings.HasPrefix(strings.TrimSpace(stderr), "recalldock:") {
				t.Fatalf("delete abc stderr did not use \"recalldock:\" prefix: %q", stderr)
			}
		})

		t.Run("guards_set_relative_root", func(t *testing.T) {
			stubExitWithPanic(t)
			_, stderr, recovered := captureOutputAndRecover(t, func() {
				cmdGuardsSet(cfg, []string{"privacy", "strict", "--root", "rel"})
			})
			if recovered == nil {
				t.Fatal("expected non-zero exit for relative --root")
			}
			if !strings.HasPrefix(strings.TrimSpace(stderr), "recalldock:") {
				t.Fatalf("guards set --root rel stderr did not use \"recalldock:\" prefix: %q", stderr)
			}
		})
	})

	t.Run("delete_missing_observation_does_not_leak_sql_no_rows", func(t *testing.T) {
		cfg := testConfig(t)
		s, err := store.New(cfg)
		if err != nil {
			t.Fatalf("store.New: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		t.Setenv("RECALLDOCK_DATA_DIR", cfg.DataDir)
		stubExitWithPanic(t)
		withArgs(t, "recalldock", "delete", "99999")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdDeleteObservation(cfg) })
		if recovered == nil {
			t.Fatal("expected non-zero exit for missing observation")
		}
		if strings.Contains(stderr, "sql: no rows") {
			t.Fatalf("delete 99999 leaked raw database/sql error: %q", stderr)
		}
	})

	t.Run("timeline_negative_id_rejected_as_invalid_without_duplicate_not_found", func(t *testing.T) {
		cfg := store.Config{DataDir: filepath.Join(t.TempDir(), "absent-db")}
		stubExitWithPanic(t)
		withArgs(t, "recalldock", "timeline", "-1")
		_, stderr, recovered := captureOutputAndRecover(t, func() { cmdTimeline(cfg) })
		if recovered == nil {
			t.Fatal("expected non-zero exit for timeline -1")
		}
		if !strings.HasPrefix(strings.TrimSpace(stderr), "recalldock:") {
			t.Fatalf("timeline -1 stderr did not use \"recalldock:\" prefix: %q", stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "invalid") && !strings.Contains(strings.ToLower(stderr), "positive") {
			t.Fatalf("timeline -1 was not rejected as invalid/positive observation id: %q", stderr)
		}
		if strings.Count(strings.ToLower(stderr), "not found") > 1 {
			t.Fatalf("timeline -1 duplicated \"not found\": %q", stderr)
		}
	})

	t.Run("setup_error_does_not_leak_install_local_py_usage", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX install-local.py setup wrapper test")
		}
		if _, err := exec.LookPath("go"); err != nil {
			t.Skip("go binary unavailable")
		}
		if _, err := exec.LookPath("python3"); err != nil {
			t.Skip("python3 unavailable")
		}
		repoRoot := repoRootFromCaller(t)
		releaseDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(releaseDir, "runtime"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(releaseDir, "tools"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"install-local.py", "gateway-migrate.py"} {
			raw, err := os.ReadFile(filepath.Join(repoRoot, "tools", name))
			if err != nil {
				t.Fatalf("read tools/%s: %v", name, err)
			}
			if err := os.WriteFile(filepath.Join(releaseDir, "tools", name), raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		binPath := filepath.Join(releaseDir, "runtime", "recalldock")
		buildCmd := exec.Command("go", "build", "-o", binPath, "./cmd/recalldock")
		buildCmd.Dir = repoRoot
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("go build: %v\n%s", err, string(out))
		}
		cmd := exec.Command(binPath, "setup", "--release", releaseDir, "--host", "codex", "--host", "codex")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected setup with duplicate --host to fail, output:\n%s", string(out))
		}
		if strings.Contains(string(out), "usage: install-local.py") {
			t.Fatalf("recalldock setup leaked internal script name in usage:\n%s", string(out))
		}
	})

	t.Run("installation_doc_not_stuck_on_0_3_27", func(t *testing.T) {
		repoRoot := repoRootFromCaller(t)
		raw, err := os.ReadFile(filepath.Join(repoRoot, "docs", "INSTALLATION.md"))
		if err != nil {
			t.Fatalf("read docs/INSTALLATION.md: %v", err)
		}
		doc := string(raw)
		if strings.Contains(doc, "0.3.27") {
			t.Fatalf("docs/INSTALLATION.md still contains stale version 0.3.27")
		}
		changelogRaw, err := os.ReadFile(filepath.Join(repoRoot, "CHANGELOG.md"))
		if err != nil {
			t.Fatalf("read CHANGELOG.md: %v", err)
		}
		currentVersion := ""
		for _, line := range strings.Split(string(changelogRaw), "\n") {
			if strings.HasPrefix(line, "## ") {
				fields := strings.Fields(strings.TrimPrefix(line, "## "))
				if len(fields) > 0 {
					currentVersion = fields[0]
				}
				break
			}
		}
		if currentVersion == "" {
			t.Fatal("failed to parse latest version from CHANGELOG.md")
		}
		if !strings.Contains(doc, currentVersion) {
			t.Fatalf("docs/INSTALLATION.md does not reference the current version %s from CHANGELOG.md", currentVersion)
		}
	})
}
