package guard

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDetectSingleHostMountStatus(t *testing.T) {
	cases := []struct {
		name, host string
		setup      func(t *testing.T, home, workspace string)
		want       MountState
	}{
		{name: "gateway compiled hooks without registration", host: "gateway", setup: func(*testing.T, string, string) {}, want: MountFullHooks},
		{name: "antigravity absent", host: "antigravity", setup: func(*testing.T, string, string) {}, want: MountNotInstalled},
		{name: "antigravity session only", host: "antigravity", setup: func(t *testing.T, _, workspace string) {
			writeMountFixture(t, filepath.Join(workspace, ".agents", "hooks.json"), "{\"SessionStart\":\"recalldock\"}")
		}, want: MountGatewayOrSession},
		{name: "antigravity legacy tool hook", host: "antigravity", setup: func(t *testing.T, _, workspace string) {
			writeMountFixture(t, filepath.Join(workspace, ".agents", "hooks.json"), "{\"PreToolUse\":\"recalldock\"}")
		}, want: MountLegacyHooks},
		{name: "dsh gateway only", host: "dsh", setup: func(t *testing.T, home, _ string) {
			writeMountFixture(t, filepath.Join(home, ".dsh", "cordis.patch.yml"), "mcp-recalldock-gateway: true")
		}, want: MountGatewayOrSession},
		{name: "dsh legacy hook", host: "dsh", setup: func(t *testing.T, home, _ string) {
			writeMountFixture(t, filepath.Join(home, ".dsh", "cordis.patch.yml"), "rabm-cordis-plugin: true")
		}, want: MountLegacyHooks},
		{name: "claude lifecycle hook", host: "claude-code", setup: func(t *testing.T, home, _ string) {
			writeMountFixture(t, filepath.Join(home, ".claude", "settings.json"), "{\"hooks\":{\"SessionStart\":\"recalldock\"}}")
		}, want: MountGatewayOrSession},
		{name: "claude legacy tool hook", host: "claude-code", setup: func(t *testing.T, home, _ string) {
			writeMountFixture(t, filepath.Join(home, ".claude", "settings.json"), "{\"hooks\":{\"PreToolUse\":\"recalldock\"}}")
		}, want: MountLegacyHooks},
		{name: "codex gateway config", host: "codex", setup: func(t *testing.T, home, _ string) {
			writeMountFixture(t, filepath.Join(home, ".codex", "config.toml"), "[mcp_servers.recalldock_gateway]")
		}, want: MountGatewayOrSession},
		{name: "codex legacy hook", host: "codex", setup: func(t *testing.T, home, _ string) {
			writeMountFixture(t, filepath.Join(home, ".codex", "hooks.json"), "{\"PreToolUse\":\"recalldock\"}")
		}, want: MountLegacyHooks},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, dataDir, workspace := t.TempDir(), t.TempDir(), t.TempDir()
			tc.setup(t, home, workspace)
			got, _ := detectSingleHostMount(tc.host, home, dataDir, workspace)
			if got != tc.want {
				t.Fatalf("detectSingleHostMount() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGatewayRegisteredMountStatus(t *testing.T) {
	dataDir := t.TempDir()
	writeMountFixture(t, filepath.Join(dataDir, "gateway.json"), "{}")
	got, detail := detectSingleHostMount("gateway", t.TempDir(), dataDir, t.TempDir())
	if got != MountFullHooks || detail != "In-process Gateway guard hooks compiled in; gateway.json present" {
		t.Fatalf("registered gateway status = %q, %q", got, detail)
	}
}

func writeMountFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadSmallRegularFileRejectsUnsafeOrUnboundedFiles(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "regular")
	if err := os.WriteFile(regular, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := readSmallRegularFile(regular, 2); !ok || string(got) != "ok" {
		t.Fatalf("regular file = %q, %v; want ok", got, ok)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tooLarge := filepath.Join(dir, "large")
	if err := os.WriteFile(tooLarge, []byte("large"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "missing"), dir, empty, tooLarge} {
		if got, ok := readSmallRegularFile(path, 2); ok || got != nil {
			t.Errorf("readSmallRegularFile(%q) = %q, %v; want nil, false", path, got, ok)
		}
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(regular, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink unavailable: %v", err)
		}
		t.Fatal(err)
	}
	if got, ok := readSmallRegularFile(link, 2); ok || got != nil {
		t.Fatalf("symlink read = %q, %v; want nil, false", got, ok)
	}
}

func TestInspectHostHookMountsReturnsReadOnlyStatusForKnownHosts(t *testing.T) {
	dataDir, home, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	got := InspectHostHookMounts(home, dataDir, workspace)
	if len(got) != 5 {
		t.Fatalf("InspectHostHookMounts returned %d hosts, want 5", len(got))
	}
	wantHosts := []string{"gateway", "antigravity", "dsh", "claude-code", "codex"}
	for i, want := range wantHosts {
		if got[i].Host != want {
			t.Errorf("host[%d] = %q, want %q", i, got[i].Host, want)
		}
		if got[i].MountState == "" || got[i].MountDetail == "" || got[i].EffectiveSummary == "" {
			t.Errorf("host %q has incomplete inspection result: %+v", want, got[i])
		}
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("inspection must not create data files, found %v", entries)
	}
}

func TestFormatEffectiveHookSummary(t *testing.T) {
	disabled := RuntimeSwitches{RABM: "off", Continuity: ContinuityOff, Privacy: PrivacyOff}
	if got := fmtEffectiveSummary("codex", disabled); got != "all=off" {
		t.Fatalf("disabled summary = %q, want all=off", got)
	}
	if got := fmtEffectiveSummary("gateway", RuntimeSwitches{Privacy: PrivacyStrict, Continuity: ContinuityStrict, Retry: true}); got != "privacy=strict, continuity=strict, retry=on, verifier=off" {
		t.Fatalf("gateway summary = %q", got)
	}
	if got := fmtEffectiveSummary("codex", RuntimeSwitches{Verifier: true}); got != "native tool guards paused" {
		t.Fatalf("native summary = %q, want paused", got)
	}
	if onOff(true) != "on" || onOff(false) != "off" {
		t.Fatal("onOff did not format both boolean states")
	}
}

func TestResolveSwitchesHonorsEmergencyDisable(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("RECALLDOCK_GUARDS", "off")
	if got := ResolveSwitches(); got.AnyEnabled() || got.AutoSnapshot {
		t.Fatalf("emergency disable left switches enabled: %+v", got)
	}
}
