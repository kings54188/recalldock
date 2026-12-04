package guard

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAutoSnapshotGuardConfigDefaultsAndOverrides(t *testing.T) {
	// 1. DefaultFileConfig enables auto_snapshot without forcing inline hooks AnyEnabled().
	def := DefaultFileConfig()
	if !def.Guards.Modules.AutoSnapshot.Enabled {
		t.Fatal("expected AutoSnapshot enabled by default")
	}

	// 2. Existing guards.json without auto_snapshot field inherits default enabled=true.
	dataDir := t.TempDir()
	legacyJSON := `{"guards":{"enabled":true,"modules":{"rabm":{"enabled":false,"mode":"off"},"continuity":{"enabled":false,"mode":"off"},"privacy":{"enabled":false,"mode":"off"},"verifier":{"enabled":false},"retry":{"enabled":false}}}}`
	if err := os.WriteFile(filepath.Join(dataDir, GuardsConfigFilename), []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	eff := ResolveEffective(dataDir, "antigravity", t.TempDir())
	if !eff.Switches.AutoSnapshot {
		t.Fatalf("expected legacy guards.json without auto_snapshot key to inherit enabled=true: %+v", eff)
	}
	if eff.Switches.AnyEnabled() {
		t.Fatalf("auto_snapshot alone must NOT trigger inline MCP AnyEnabled(): %+v", eff.Switches)
	}

	// 3. Explicit disable in guards.json turns off AutoSnapshot.
	fcfg, _, err := LoadConfigFile(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	fcfg.Guards.Modules.AutoSnapshot.Enabled = false
	if err := SaveConfigFile(dataDir, fcfg); err != nil {
		t.Fatal(err)
	}
	effOff := ResolveEffective(dataDir, "antigravity", t.TempDir())
	if effOff.Switches.AutoSnapshot {
		t.Fatalf("expected AutoSnapshot=false after saving disabled config")
	}

	// 4. Env override RECALLDOCK_GUARDS_AUTO_SNAPSHOT=on / off works cleanly.
	t.Setenv("RECALLDOCK_GUARDS_AUTO_SNAPSHOT", "on")
	if !ResolveEffective(dataDir, "antigravity", t.TempDir()).Switches.AutoSnapshot {
		t.Fatal("expected RECALLDOCK_GUARDS_AUTO_SNAPSHOT=on to override file")
	}

	// 5. Master kill switch RECALLDOCK_GUARDS=off disables AutoSnapshot too.
	t.Setenv("RECALLDOCK_GUARDS", "off")
	if ResolveEffective(dataDir, "antigravity", t.TempDir()).Switches.AutoSnapshot {
		t.Fatal("expected RECALLDOCK_GUARDS=off master kill-switch to disable AutoSnapshot")
	}
}
