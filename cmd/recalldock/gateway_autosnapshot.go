package main

import (
	"context"
	"os"
	"strings"
	"time"

	"recalldock.local/recalldock/internal/guard"
	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/workcapture"
)

// readParentProcessCWD is overridden in unit tests to exercise Linux parent-CWD
// penetration and non-Linux fallback deterministically.
var readParentProcessCWD = parentProcessCWD

// resolveAutoSnapshotCWD determines the real project workspace directory for
// sidecar auto-snapshot observation. When a host launches `gateway serve` from
// its plugin installation directory (e.g. Antigravity's PLUGIN_ROOT or Claude's
// plugin cache), it penetrates to the parent host process's CWD on Linux or
// enables bounded active-session workspace resolution for Antigravity, ensuring
// snapshots are never attributed to a plugin install directory.
func resolveAutoSnapshotCWD(host, processCWD string) (effectiveCWD string, allowAGFallback bool, ok bool) {
	cwd := strings.TrimSpace(processCWD)
	if cwd == "" {
		return "", false, false
	}
	if !workcapture.IsPluginInstallDir(cwd) {
		return cwd, false, true
	}

	if parentCWD, err := readParentProcessCWD(); err == nil {
		parentCWD = strings.TrimSpace(parentCWD)
		if parentCWD != "" && !workcapture.IsPluginInstallDir(parentCWD) {
			if info, statErr := os.Stat(parentCWD); statErr == nil && info.IsDir() {
				return parentCWD, false, true
			}
		}
	}

	if strings.EqualFold(strings.TrimSpace(host), workcapture.HostAntigravity) {
		return "", true, true
	}
	return "", false, false
}

// startAutoSnapshotObserver starts the Phase 2 silent sidecar snapshot observer
// when enabled in guards.json (default on, one-click toggleable). It is fully
// decoupled from MCP request handling and strictly fail-open for supported
// hosts, while failing closed (zero polling) for unsupported explicit hosts.
func startAutoSnapshotObserver(ctx context.Context, dataDir, host string, ops *opsstore.Store) *workcapture.Observer {
	if ops == nil {
		return nil
	}
	normHost := strings.ToLower(strings.TrimSpace(host))
	if normHost != "" && normHost != workcapture.HostAuto && !workcapture.IsSupportedCaptureHost(normHost) {
		return nil
	}
	processCWD, err := os.Getwd()
	if err != nil || processCWD == "" {
		return nil
	}
	cwd, allowAGFallback, ok := resolveAutoSnapshotCWD(normHost, processCWD)
	if !ok {
		return nil
	}
	eff := guard.ResolveEffective(dataDir, normHost, cwd)
	if !eff.Switches.AutoSnapshot {
		return nil
	}
	ac := eff.AutoSnapshot
	cfg := workcapture.ObserverConfig{
		CWD:                            cwd,
		Host:                           normHost,
		AllowActiveAntigravityFallback: allowAGFallback,
		AnomalyThreshold:               ac.AnomalyThreshold,
	}
	if ac.PollIntervalMs > 0 {
		cfg.PollInterval = time.Duration(ac.PollIntervalMs) * time.Millisecond
	}
	if ac.CooldownMs > 0 {
		cfg.Cooldown = time.Duration(ac.CooldownMs) * time.Millisecond
	}
	if ac.HeartbeatMs > 0 {
		cfg.HeartbeatInterval = time.Duration(ac.HeartbeatMs) * time.Millisecond
	}
	if ac.ExitFlushTimeoutMs > 0 {
		cfg.ExitFlushTimeout = time.Duration(ac.ExitFlushTimeoutMs) * time.Millisecond
	}
	obs := workcapture.NewObserver(ops, cfg)
	if obs == nil {
		return nil
	}
	obs.Start(ctx)
	return obs
}
