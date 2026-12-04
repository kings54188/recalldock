package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"recalldock.local/recalldock/internal/store"
)

func TestCmdDoctorGuardsAndGuardsCLI(t *testing.T) {
	nonExistentDataDir := filepath.Join(t.TempDir(), "never-created")
	cfg := store.Config{DataDir: nonExistentDataDir}
	unboundRoot := t.TempDir()

	// 1. Read-only `doctor guards --json` shows Default-ON modules + HostMounts without creating DataDir!
	withArgs(t, "recalldock", "doctor", "guards", "--json", "--root", unboundRoot, "--host", "dsh")
	stdout, stderr := captureOutput(t, func() { cmdDoctor(cfg) })
	if stderr != "" {
		t.Fatalf("unexpected stderr: %s", stderr)
	}
	var rep GuardsDoctorReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("invalid doctor guards JSON: %v\n%s", err, stdout)
	}
	if rep.Status != "ok" || !rep.MasterEnabled || len(rep.Modules) != 6 || len(rep.HostMounts) != 1 || rep.Modules[5].Module != "auto_snapshot" || !rep.Modules[5].Enabled {
		t.Fatalf("unexpected default-on doctor guards report: %+v", rep)
	}
	if _, err := os.Stat(nonExistentDataDir); !os.IsNotExist(err) {
		t.Fatalf("doctor guards must be strictly read-only and never create DataDir: %v", err)
	}

	// 2. `recalldock guards disable` -> `enable` -> `set` -> `allowlist`
	cliDataDir := t.TempDir()
	cliCfg := store.Config{DataDir: cliDataDir}
	withArgs(t, "recalldock", "guards", "disable")
	_, _ = captureOutput(t, func() { cmdGuards(cliCfg) })

	withArgs(t, "recalldock", "guards", "status", "--json")
	stOffOut, _ := captureOutput(t, func() { cmdGuards(cliCfg) })
	var repOff GuardsDoctorReport
	_ = json.Unmarshal([]byte(stOffOut), &repOff)
	if repOff.MasterEnabled || repOff.Modules[0].Enabled {
		t.Fatalf("expected master & modules disabled after `guards disable`: %+v", repOff)
	}

	withArgs(t, "recalldock", "guards", "enable")
	_, _ = captureOutput(t, func() { cmdGuards(cliCfg) })
	withArgs(t, "recalldock", "guards", "set", "rabm", "nudge", "--host", "codex")
	_, _ = captureOutput(t, func() { cmdGuards(cliCfg) })

	withArgs(t, "recalldock", "doctor", "guards", "--json", "--host", "codex")
	stCodexOut, _ := captureOutput(t, func() { cmdDoctor(cliCfg) })
	var repCodex GuardsDoctorReport
	_ = json.Unmarshal([]byte(stCodexOut), &repCodex)
	if repCodex.Modules[0].Mode != "observe" || repCodex.Modules[0].Enabled {
		t.Fatalf("expected diagnostic-only RABM after legacy mode saved, got %+v", repCodex.Modules[0])
	}
}
