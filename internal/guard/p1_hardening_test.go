package guard_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"recalldock.local/recalldock/internal/guard"
	"recalldock.local/recalldock/internal/rabm"
)

func TestGuardConfigurationRejectsLinkedUpdates(t *testing.T) {
	data := t.TempDir()
	cfg := guard.DefaultFileConfig()
	if err := guard.SaveConfigFile(data, cfg); err != nil {
		t.Fatal(err)
	}
	path := guard.ConfigFilePath(data)
	alias := filepath.Join(data, "alias.json")
	if err := os.Link(path, alias); err != nil {
		t.Skipf("filesystem does not support hard links: %v", err)
	}
	if !guard.IsProtectedGuardConfigMutation(data, data, map[string]any{"path": alias}) {
		t.Fatal("linked file was outside the config mutation guard")
	}
	cfg.Guards.Enabled = false
	if err := guard.SaveConfigFile(data, cfg); err == nil {
		t.Fatal("overwrote a multiply-linked config")
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := guard.SaveConfigFile(data, cfg); err != nil {
		t.Fatal(err)
	}
}

func TestGuardLegacyPrivacyConfigurationWritesBackStrict(t *testing.T) {
	data, root := t.TempDir(), t.TempDir()
	original := `{"guards":{"modules":{"privacy":{"enabled":true,"mode":"redact"}},"hosts":{"gateway":{"privacy":"redact","retry":false}},"projects":{` +
		strconv.Quote(root) + `:{"privacy":"redact"}},"privacy_allowlist":{"paths":["sample"],"prefixes":["example_"]}}}`
	path := guard.ConfigFilePath(data)
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := guard.LoadConfigFile(data)
	if err != nil || cfg.Guards.Modules.Privacy.Mode != "strict" || cfg.Guards.Hosts["gateway"].Privacy != "strict" || cfg.Guards.Projects[guard.CanonicalPath(root)].Privacy != "strict" {
		t.Fatalf("legacy mode did not normalize: %v", err)
	}
	if err := guard.SaveConfigFile(data, cfg); err != nil {
		t.Fatal(err)
	}
	got, _, err := guard.LoadConfigFile(data)
	override := got.Guards.Hosts["gateway"]
	if err != nil || override.Retry == nil || *override.Retry || !slices.Equal(got.Guards.PrivacyAllowlist.Paths, []string{"sample"}) {
		t.Fatalf("writeback lost an unrelated setting: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "redact") {
		t.Fatalf("writeback retained the legacy spelling: %v", err)
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("writeback did not set private file permissions: %v", err)
	}
}

func TestP1ConfigPrecedenceLinkedWorktreeInheritanceAndSelfProtection(t *testing.T) {
	dataDir := t.TempDir()

	// Defaults leave the retired native runtime paths inactive.
	effDSH := guard.ResolveEffective(dataDir, "dsh", "")
	if !effDSH.MasterEnabled || effDSH.Switches.RABM != rabm.ModeOff || effDSH.Switches.Privacy != guard.PrivacyWarn || effDSH.Switches.Continuity != guard.ContinuityStrict {
		t.Fatalf("unexpected DSH default switches: %+v", effDSH.Switches)
	}
	effCodex := guard.ResolveEffective(dataDir, "codex", "")
	if effCodex.Switches.RABM != rabm.ModeOff || effCodex.Switches.Privacy != guard.PrivacyWarn {
		t.Fatalf("expected Codex default rabm=off & privacy=warn, got %+v", effCodex.Switches)
	}
	effGW := guard.ResolveEffective(dataDir, "recalldock_gateway", "")
	if effGW.Switches.Privacy != guard.PrivacyWarn || !effGW.Switches.Retry || !effGW.Switches.Verifier {
		t.Fatalf("expected Gateway default privacy=warn & retry/verifier=true, got %+v", effGW.Switches)
	}

	// 2. Linked Git worktree inherits main repo's allowlist & project switches while keeping canonical root isolated!
	mainRepo := t.TempDir()
	wtRepo := filepath.Join(t.TempDir(), "wt-feature")
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	runGit(mainRepo, "init", "-q")
	runGit(mainRepo, "config", "user.email", "t@local")
	runGit(mainRepo, "config", "user.name", "T")
	runGit(mainRepo, "commit", "-q", "--allow-empty", "-m", "init")
	runGit(mainRepo, "worktree", "add", "-q", "--detach", wtRepo, "HEAD")

	fcfg := guard.DefaultFileConfig()
	fcfg.Guards.Projects = map[string]guard.ProjectGuardOverride{
		mainRepo: {
			RABM:    "nudge",
			Privacy: "strict",
			PrivacyAllowlist: &guard.PrivacyAllowlist{
				Prefixes: []string{"proj-mock-"},
			},
		},
	}
	if err := guard.SaveConfigFile(dataDir, fcfg); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(guard.ConfigFilePath(dataDir))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("expected guards.json 0600 permissions, got %v %v", fi, err)
		}
	}

	effWT := guard.ResolveEffective(dataDir, "codex", wtRepo)
	if effWT.Switches.RABM != rabm.ModeObserve || effWT.Switches.Privacy != guard.PrivacyStrict || effWT.InheritedFromMainRoot == "" {
		t.Fatalf("expected linked worktree to inherit main project override (> host codex shadow), got %+v", effWT)
	}
	sawProjPrefix := false
	for _, p := range effWT.Allowlist.Prefixes {
		if p == "proj-mock-" {
			sawProjPrefix = true
		}
	}
	if !sawProjPrefix {
		t.Fatalf("expected linked worktree to inherit main repo privacy_allowlist, got %+v", effWT.Allowlist)
	}

	// 3. Emergency env master switch (`RECALLDOCK_GUARDS=off`) overrides everything!
	t.Setenv("RECALLDOCK_GUARDS", "off")
	effEnvOff := guard.ResolveEffective(dataDir, "codex", wtRepo)
	if effEnvOff.Switches.AnyEnabled() {
		t.Fatalf("RECALLDOCK_GUARDS=off must disable all modules: %+v", effEnvOff.Switches)
	}
	t.Setenv("RECALLDOCK_GUARDS", "")

	for _, args := range []map[string]any{
		{"Path": guard.ConfigFilePath(dataDir), "Replacement": "new config"},
		{"command": "recalldock guards disable"},
	} {
		if !guard.IsProtectedGuardConfigMutation(dataDir, mainRepo, args) {
			t.Fatalf("guard configuration boundary not protected")
		}
	}
	for _, args := range []map[string]any{
		{"Path": filepath.Join(mainRepo, "guards.json"), "Replacement": "dataset"},
		{"input": "the appendix mentions recalldock guards disable"},
	} {
		if guard.IsProtectedGuardConfigMutation(dataDir, mainRepo, args) {
			t.Fatalf("ordinary document falsely treated as guard mutation")
		}
	}
}

func TestGuardConfigPreservesUnknownFieldsAndKnownDeletions(t *testing.T) {
	data, root := t.TempDir(), t.TempDir()
	body := "{\"future_top\":{\"int\":9007199254740993},\"guards\":{\"future_guard\":null,\"modules\":{\"privacy\":{\"enabled\":true,\"mode\":\"redact\",\"future_mode\":[1,2]}},\"hosts\":{\"dsh\":{\"privacy\":\"warn\",\"future_host\":\"retain\"},\"gateway\":{\"privacy\":\"strict\"}},\"projects\":{" + strconv.Quote(root) + ":{\"privacy\":\"warn\",\"future_project\":{\"name\":\"retain\"}}}}}"
	path := guard.ConfigFilePath(data)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := guard.LoadConfigFile(data)
	if err != nil {
		t.Fatal(err)
	}
	delete(cfg.Guards.Hosts, "dsh")
	delete(cfg.Guards.Hosts, "gateway")
	delete(cfg.Guards.Projects, guard.CanonicalPath(root))
	if err := guard.SaveConfigFile(data, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{"9007199254740993", "\"future_guard\": null", "\"future_mode\"", "\"future_host\": \"retain\"", "\"future_project\""} {
		if !strings.Contains(string(got), fragment) {
			t.Fatalf("lost forward setting %s", fragment)
		}
	}
	for _, fragment := range []string{"\"gateway\":", "\"privacy\": \"warn\"", "\"redact\""} {
		if strings.Contains(string(got), fragment) {
			t.Fatalf("restored a deleted known setting %s", fragment)
		}
	}
}
