package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/store"
	"recalldock.local/recalldock/internal/workcapture"
)

func TestResolveAutoSnapshotCWDPluginPenetration(t *testing.T) {
	realWS := t.TempDir()
	agPluginDir := filepath.Join(t.TempDir(), ".gemini", "config", "plugins", "recalldock")
	claudePluginDir := filepath.Join(t.TempDir(), ".claude", "plugins", "cache", "recalldock-local", "recalldock", "0.3.26")
	if err := os.MkdirAll(agPluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(claudePluginDir, 0o755); err != nil {
		t.Fatal(err)
	}

	orig := readParentProcessCWD
	t.Cleanup(func() { readParentProcessCWD = orig })

	// 1. Linux primary path: parent CWD penetrates AGY plugin dir to real workspace.
	readParentProcessCWD = func() (string, error) { return realWS, nil }
	cwd, allowFB, ok := resolveAutoSnapshotCWD(workcapture.HostAntigravity, agPluginDir)
	if !ok || allowFB || cwd != realWS {
		t.Fatalf("expected parent CWD penetration to %q, got cwd=%q allowFB=%v ok=%v", realWS, cwd, allowFB, ok)
	}

	// 2. Linux primary path: Claude plugin dir also penetrates to real workspace.
	cwd, allowFB, ok = resolveAutoSnapshotCWD(workcapture.HostClaudeCode, claudePluginDir)
	if !ok || allowFB || cwd != realWS {
		t.Fatalf("expected claude parent CWD penetration to %q, got cwd=%q allowFB=%v ok=%v", realWS, cwd, allowFB, ok)
	}

	// 3. Non-Linux / unreadable parent CWD: AGY enables active-session fallback (never plugin dir).
	readParentProcessCWD = func() (string, error) { return "", errors.ErrUnsupported }
	cwd, allowFB, ok = resolveAutoSnapshotCWD(workcapture.HostAntigravity, agPluginDir)
	if !ok || !allowFB || cwd != "" {
		t.Fatalf("expected AGY fallback mode, got cwd=%q allowFB=%v ok=%v", cwd, allowFB, ok)
	}

	// 4. Non-Linux / unreadable parent CWD: Claude plugin fails closed (never attributes to plugin dir).
	cwd, allowFB, ok = resolveAutoSnapshotCWD(workcapture.HostClaudeCode, claudePluginDir)
	if ok || allowFB || cwd != "" {
		t.Fatalf("expected Claude plugin without parent CWD to fail closed, got cwd=%q allowFB=%v ok=%v", cwd, allowFB, ok)
	}

	// 5. Unsupported explicit host never starts sidecar observer.
	dataDir := t.TempDir()
	ops, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	if obs := startAutoSnapshotObserver(context.Background(), dataDir, "cursor", ops); obs != nil {
		obs.StopAndFlush()
		t.Fatalf("expected nil observer for unsupported explicit host")
	}
}

func TestDoctorGuardsAutoSnapshotHostCapability(t *testing.T) {
	dataDir := t.TempDir()
	cfg := store.Config{DataDir: dataDir}

	for _, supported := range []string{"antigravity", "dsh", "claude-code", "codex"} {
		rep := buildGuardsDoctorReport(cfg, "", "", supported)
		var mod *ModuleDiagnostic
		for i := range rep.Modules {
			if rep.Modules[i].Module == "auto_snapshot" {
				mod = &rep.Modules[i]
				break
			}
		}
		if mod == nil {
			t.Fatalf("missing auto_snapshot module for %q", supported)
		}
		if !mod.Enabled || mod.Mode != "sidecar" || mod.ReasonCode != "ACTIVE_GATEWAY_SIDECAR_FAIL_OPEN" {
			t.Fatalf("expected supported host %q active sidecar, got %+v", supported, *mod)
		}
	}

	for _, unsupported := range []string{"recalldock_gateway", "cursor"} {
		rep := buildGuardsDoctorReport(cfg, "", "", unsupported)
		var mod *ModuleDiagnostic
		for i := range rep.Modules {
			if rep.Modules[i].Module == "auto_snapshot" {
				mod = &rep.Modules[i]
				break
			}
		}
		if mod == nil {
			t.Fatalf("missing auto_snapshot module for %q", unsupported)
		}
		if mod.Enabled || mod.Mode != "unsupported" || mod.ReasonCode != "UNSUPPORTED_HOST_LOG_PARSER" {
			t.Fatalf("expected unsupported host %q fail-closed status, got %+v", unsupported, *mod)
		}
	}
}
