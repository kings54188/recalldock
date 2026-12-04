package guard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

type MountState string

const (
	MountFullHooks        MountState = "MOUNTED_FULL_HOOKS"
	MountGatewayOrSession MountState = "MOUNTED_GATEWAY_OR_SESSION_ONLY"
	MountNotInstalled     MountState = "NOT_MOUNTED"
	MountLegacyHooks      MountState = "LEGACY_HOOK_CONFIGURED"
)

type HostMountStatus struct {
	Host             string     `json:"host"`
	ConfigIntentOn   bool       `json:"config_intent_on"`
	EffectiveSummary string     `json:"effective_summary"`
	MountState       MountState `json:"mount_state"`
	MountDetail      string     `json:"mount_detail"`
}

// InspectHostHookMounts performs a strictly read-only inspection of host plugin/hook
// files (never reading credentials or tokens) so both `doctor guards` and
// `recalldock ui` display Config Intent (ON/OFF) alongside Actual Hook Mount Status (§2.2).
func InspectHostHookMounts(homeDir, dataDir, workspaceRoot string) []HostMountStatus {
	if strings.TrimSpace(homeDir) == "" {
		homeDir, _ = os.UserHomeDir()
	}
	hosts := []string{"gateway", "antigravity", "dsh", "claude-code", "codex"}
	out := make([]HostMountStatus, 0, len(hosts))

	for _, h := range hosts {
		eff := ResolveEffective(dataDir, h, workspaceRoot)
		intentOn := eff.Switches.AnyEnabled()
		summary := fmtEffectiveSummary(h, eff.Switches)
		ms, detail := detectSingleHostMount(h, homeDir, dataDir, workspaceRoot)
		out = append(out, HostMountStatus{
			Host:             h,
			ConfigIntentOn:   intentOn,
			EffectiveSummary: summary,
			MountState:       ms,
			MountDetail:      detail,
		})
	}
	return out
}

func fmtEffectiveSummary(host string, sw RuntimeSwitches) string {
	if !sw.AnyEnabled() {
		return "all=off"
	}
	if host == "gateway" {
		return "privacy=" + string(sw.Privacy) + ", continuity=" + string(sw.Continuity) +
			", retry=" + onOff(sw.Retry) + ", verifier=" + onOff(sw.Verifier)
	}
	return "native tool guards paused"
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func detectSingleHostMount(host, homeDir, dataDir, workspaceRoot string) (MountState, string) {
	switch host {
	case "gateway":
		gwPath := filepath.Join(filepath.Clean(dataDir), "gateway.json")
		if dataDir == "" && homeDir != "" {
			gwPath = filepath.Join(homeDir, ".recalldock", "gateway.json")
		}
		if fi, err := os.Lstat(gwPath); err == nil && fi.Mode().IsRegular() {
			return MountFullHooks, "In-process Gateway guard hooks compiled in; gateway.json present"
		}
		return MountFullHooks, "In-process Gateway guard hooks compiled in (gateway.json created on first server registration)"

	case "antigravity":
		// Check workspace .agents/hooks.json first, then ~/.gemini/config/plugins/recalldock/hooks.json
		var paths []string
		if workspaceRoot != "" {
			paths = append(paths, filepath.Join(workspaceRoot, ".agents", "hooks.json"))
		}
		if homeDir != "" {
			paths = append(paths, filepath.Join(homeDir, ".gemini", "config", "plugins", "recalldock", "hooks.json"))
		}
		sawSessionOnly := false
		for _, p := range paths {
			raw, ok := readSmallRegularFile(p, 128*1024)
			if !ok {
				continue
			}
			s := string(raw)
			if strings.Contains(s, "recalldock") && strings.Contains(s, "PreToolUse") {
				return MountLegacyHooks, "Legacy tool hook found; candidate returns no directive"
			}
			if strings.Contains(s, "SessionStart") && strings.Contains(s, "recalldock") {
				sawSessionOnly = true
			}
		}
		if sawSessionOnly {
			return MountGatewayOrSession, "Plugin SessionStart + MCP Gateway mounted; native PreToolUse/PostToolUse hooks not mounted in hooks.json"
		}
		return MountNotInstalled, "Antigravity RecallDock plugin hooks.json not found"

	case "dsh":
		if homeDir == "" {
			return MountNotInstalled, "HOME unavailable"
		}
		patchPath := filepath.Join(homeDir, ".dsh", "cordis.patch.yml")
		raw, ok := readSmallRegularFile(patchPath, 128*1024)
		if !ok {
			return MountNotInstalled, "~/.dsh/cordis.patch.yml not found"
		}
		s := string(raw)
		hasCordisGuard := strings.Contains(s, "rabm-cordis-plugin") || strings.Contains(s, "recalldock-rabm-cordis")
		hasGateway := strings.Contains(s, "mcp-recalldock-gateway")
		if hasCordisGuard {
			return MountLegacyHooks, "Legacy Cordis overlay found; candidate compatibility module registers no hooks"
		}
		if hasGateway {
			return MountGatewayOrSession, "MCP Gateway configured in ~/.dsh/cordis.patch.yml"
		}
		return MountNotInstalled, "RecallDock not present in ~/.dsh/cordis.patch.yml"

	case "claude-code":
		if homeDir == "" {
			return MountNotInstalled, "HOME unavailable"
		}
		settingsPath := filepath.Join(homeDir, ".claude", "settings.json")
		if raw, ok := readSmallRegularFile(settingsPath, 256*1024); ok {
			var parsed map[string]any
			if json.Unmarshal(raw, &parsed) == nil {
				if hooksObj, ok := parsed["hooks"].(map[string]any); ok {
					b, _ := json.Marshal(hooksObj)
					hs := string(b)
					if strings.Contains(hs, "recalldock") && strings.Contains(hs, "PreToolUse") {
						return MountLegacyHooks, "Legacy tool hook found; candidate returns no directive"
					}
					if strings.Contains(hs, "recalldock") {
						return MountGatewayOrSession, "Claude Code lifecycle hook mounted (SessionStart/End only)"
					}
				}
			}
		}
		if _, ok := readSmallRegularFile(filepath.Join(homeDir, ".recalldock", "claude-gateway.json"), 64*1024); ok {
			return MountGatewayOrSession, "Claude MCP Gateway configured; native PreToolUse hooks not mounted in ~/.claude/settings.json"
		}
		return MountNotInstalled, "Claude Code RecallDock hooks/gateway not found"

	case "codex":
		if homeDir == "" {
			return MountNotInstalled, "HOME unavailable"
		}
		for _, hp := range []string{
			filepath.Join(homeDir, ".codex", "hooks.json"),
			filepath.Join(homeDir, ".codex", "plugins"),
		} {
			if raw, ok := readSmallRegularFile(hp, 256*1024); ok {
				s := string(raw)
				if strings.Contains(s, "recalldock") && strings.Contains(s, "PreToolUse") {
					return MountLegacyHooks, "Legacy tool hook found; candidate returns no directive"
				}
			}
		}
		if raw, ok := readSmallRegularFile(filepath.Join(homeDir, ".codex", "config.toml"), 256*1024); ok {
			if strings.Contains(string(raw), "recalldock_gateway") {
				return MountGatewayOrSession, "Codex MCP Gateway mounted in ~/.codex/config.toml; native PreToolUse hooks not mounted"
			}
		}
		return MountNotInstalled, "Codex RecallDock hooks/gateway not found"
	}
	return MountNotInstalled, "unknown host"
}

func readSmallRegularFile(p string, maxBytes int64) ([]byte, bool) {
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > maxBytes {
		return nil, false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	return b, true
}
