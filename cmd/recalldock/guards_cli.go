package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"recalldock.local/recalldock/internal/guard"
	"recalldock.local/recalldock/internal/store"
)

// cmdGuards manages RecallDock's fused A3 runtime guard configuration
// (`~/.recalldock/guards.json`, 0600 atomic replace) with zero new processes.
func cmdGuards(cfg store.Config) {
	args := os.Args[2:]
	if len(args) == 0 || args[0] == "status" || strings.HasPrefix(args[0], "--") {
		if len(args) > 0 && args[0] == "status" {
			args = args[1:]
		}
		if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
			printGuardsUsage()
			return
		}
		cmdDoctorGuards(cfg, args)
		return
	}

	switch args[0] {
	case "help", "-h", "--help":
		printGuardsUsage()

	case "enable", "on":
		fcfg, _, err := guard.LoadConfigFile(cfg.DataDir)
		if err != nil {
			fatal(err)
			return
		}
		fcfg.Guards.Enabled = true
		if err := guard.SaveConfigFile(cfg.DataDir, fcfg); err != nil {
			fatal(err)
			return
		}
		fmt.Printf("guards enabled in %s\n", guard.ConfigFilePath(cfg.DataDir))

	case "disable", "off":
		fcfg, _, err := guard.LoadConfigFile(cfg.DataDir)
		if err != nil {
			fatal(err)
			return
		}
		fcfg.Guards.Enabled = false
		if err := guard.SaveConfigFile(cfg.DataDir, fcfg); err != nil {
			fatal(err)
			return
		}
		fmt.Printf("guards disabled in %s (core project isolation, tiered-v4, Work CAS, and strict Gateway grants remain active)\n", guard.ConfigFilePath(cfg.DataDir))

	case "reset":
		def := guard.DefaultFileConfig()
		if err := guard.SaveConfigFile(cfg.DataDir, def); err != nil {
			fatal(err)
			return
		}
		fmt.Printf("guards configuration reset to defaults in %s\n", guard.ConfigFilePath(cfg.DataDir))

	case "set":
		cmdGuardsSet(cfg, args[1:])

	case "allowlist":
		cmdGuardsAllowlist(cfg, args[1:])

	default:
		printGuardsUsage()
		fatal(fmt.Errorf("unknown guards subcommand %q", args[0]))
	}
}

func normalizeGuardModuleName(raw string) string {
	mod := strings.ToLower(strings.TrimSpace(raw))
	switch mod {
	case "continuity_guard", "continuity-guard":
		return "continuity"
	case "privacy_guard", "privacy-guard":
		return "privacy"
	case "task_verifier", "task-verifier":
		return "verifier"
	case "safe_retry", "safe-retry":
		return "retry"
	case "auto-snapshot", "autosnapshot":
		return "auto_snapshot"
	default:
		return mod
	}
}

func isValidGuardHost(host string) bool {
	switch host {
	case "codex", "claude-code", "dsh", "antigravity", "gateway":
		return true
	default:
		return false
	}
}

func cmdGuardsSet(cfg store.Config, args []string) {
	if len(args) < 2 {
		fatal(fmt.Errorf("usage: recalldock guards set <rabm|continuity|privacy|verifier|retry|auto_snapshot> <value> [--host HOST] [--root ABS_PATH]"))
		return
	}
	mod := normalizeGuardModuleName(args[0])
	val := strings.ToLower(strings.TrimSpace(args[1]))
	hostOpt := ""
	rootOpt := ""
	for i := 2; i < len(args); i++ {
		switch args[i] {
		case "--host":
			if i+1 >= len(args) {
				fatal(fmt.Errorf("--host requires a value"))
				return
			}
			hostOpt = strings.ToLower(strings.TrimSpace(args[i+1]))
			if hostOpt == "recalldock_gateway" {
				hostOpt = "gateway"
			}
			if !isValidGuardHost(hostOpt) {
				fatal(fmt.Errorf("unknown guard host %q (want codex|claude-code|dsh|antigravity|gateway)", args[i+1]))
				return
			}
			i++
		case "--root":
			if i+1 >= len(args) {
				fatal(fmt.Errorf("--root requires an absolute path"))
				return
			}
			rootOpt = strings.TrimSpace(args[i+1])
			if !filepath.IsAbs(rootOpt) {
				fatal(fmt.Errorf("--root must be an absolute path"))
				return
			}
			rootOpt = guard.CanonicalPath(rootOpt)
			i++
		default:
			fatal(fmt.Errorf("unknown flag %q", args[i]))
			return
		}
	}

	fcfg, _, err := guard.LoadConfigFile(cfg.DataDir)
	if err != nil {
		fatal(err)
		return
	}
	parseOn := func(v string) (bool, error) {
		switch v {
		case "on", "true", "1", "enabled":
			return true, nil
		case "off", "false", "0", "disabled":
			return false, nil
		default:
			return false, fmt.Errorf("invalid boolean value %q (want on|off)", v)
		}
	}

	if rootOpt != "" {
		if fcfg.Guards.Projects == nil {
			fcfg.Guards.Projects = map[string]guard.ProjectGuardOverride{}
		}
		pov := fcfg.Guards.Projects[rootOpt]
		switch mod {
		case "enabled", "all":
			b, err := parseOn(val)
			if err != nil {
				fatal(err)
				return
			}
			pov.Enabled = &b
		case "rabm":
			pov.RABM = val
		case "continuity":
			pov.Continuity = val
		case "privacy":
			pov.Privacy = val
		case "verifier":
			b, err := parseOn(val)
			if err != nil {
				fatal(err)
				return
			}
			pov.Verifier = &b
		case "retry":
			b, err := parseOn(val)
			if err != nil {
				fatal(err)
				return
			}
			pov.Retry = &b
		case "auto_snapshot", "auto-snapshot", "autosnapshot":
			b, err := parseOn(val)
			if err != nil {
				fatal(err)
				return
			}
			pov.AutoSnapshot = &b
		default:
			fatal(fmt.Errorf("unknown guard module %q", mod))
			return
		}
		fcfg.Guards.Projects[rootOpt] = pov
	} else if hostOpt != "" {
		if fcfg.Guards.Hosts == nil {
			fcfg.Guards.Hosts = map[string]guard.HostGuardOverride{}
		}
		hov := fcfg.Guards.Hosts[hostOpt]
		switch mod {
		case "enabled", "all":
			b, err := parseOn(val)
			if err != nil {
				fatal(err)
				return
			}
			hov.Enabled = &b
		case "rabm":
			hov.RABM = val
		case "continuity":
			hov.Continuity = val
		case "privacy":
			hov.Privacy = val
		case "verifier":
			b, err := parseOn(val)
			if err != nil {
				fatal(err)
				return
			}
			hov.Verifier = &b
		case "retry":
			b, err := parseOn(val)
			if err != nil {
				fatal(err)
				return
			}
			hov.Retry = &b
		case "auto_snapshot", "auto-snapshot", "autosnapshot":
			b, err := parseOn(val)
			if err != nil {
				fatal(err)
				return
			}
			hov.AutoSnapshot = &b
		default:
			fatal(fmt.Errorf("unknown guard module %q", mod))
			return
		}
		fcfg.Guards.Hosts[hostOpt] = hov
	} else {
		switch mod {
		case "rabm":
			if val == "off" || val == "false" || val == "0" {
				fcfg.Guards.Modules.RABM.Enabled = false
			} else {
				fcfg.Guards.Modules.RABM.Enabled = true
				fcfg.Guards.Modules.RABM.Mode = val
			}
		case "continuity":
			if val == "off" || val == "false" || val == "0" {
				fcfg.Guards.Modules.Continuity.Enabled = false
			} else {
				fcfg.Guards.Modules.Continuity.Enabled = true
				fcfg.Guards.Modules.Continuity.Mode = val
			}
		case "privacy":
			if val == "off" || val == "false" || val == "0" {
				fcfg.Guards.Modules.Privacy.Enabled = false
			} else {
				fcfg.Guards.Modules.Privacy.Enabled = true
				fcfg.Guards.Modules.Privacy.Mode = val
			}
		case "verifier":
			b, err := parseOn(val)
			if err != nil {
				fatal(err)
				return
			}
			fcfg.Guards.Modules.Verifier.Enabled = b
		case "retry":
			b, err := parseOn(val)
			if err != nil {
				fatal(err)
				return
			}
			fcfg.Guards.Modules.Retry.Enabled = b
		case "auto_snapshot", "auto-snapshot", "autosnapshot":
			b, err := parseOn(val)
			if err != nil {
				fatal(err)
				return
			}
			fcfg.Guards.Modules.AutoSnapshot.Enabled = b
		default:
			fatal(fmt.Errorf("unknown guard module %q (want rabm|continuity|privacy|verifier|retry|auto_snapshot)", mod))
			return
		}
	}

	if err := guard.SaveConfigFile(cfg.DataDir, fcfg); err != nil {
		fatal(err)
		return
	}
	fmt.Printf("updated %s=%s in %s\n", mod, val, guard.ConfigFilePath(cfg.DataDir))
}

func cmdGuardsAllowlist(cfg store.Config, args []string) {
	if len(args) < 2 {
		fatal(fmt.Errorf("usage: recalldock guards allowlist <add-path|remove-path|add-prefix|remove-prefix> <value>"))
		return
	}
	action := strings.ToLower(strings.TrimSpace(args[0]))
	val := strings.TrimSpace(args[1])
	if val == "" {
		fatal(fmt.Errorf("allowlist value must not be empty"))
		return
	}
	fcfg, _, err := guard.LoadConfigFile(cfg.DataDir)
	if err != nil {
		fatal(err)
		return
	}
	removeStr := func(list []string, target string) []string {
		out := make([]string, 0, len(list))
		for _, item := range list {
			if item != target {
				out = append(out, item)
			}
		}
		return out
	}
	addStr := func(list []string, target string) []string {
		for _, item := range list {
			if item == target {
				return list
			}
		}
		return append(list, target)
	}

	switch action {
	case "add-path":
		fcfg.Guards.PrivacyAllowlist.Paths = addStr(fcfg.Guards.PrivacyAllowlist.Paths, val)
	case "remove-path":
		fcfg.Guards.PrivacyAllowlist.Paths = removeStr(fcfg.Guards.PrivacyAllowlist.Paths, val)
	case "add-prefix":
		fcfg.Guards.PrivacyAllowlist.Prefixes = addStr(fcfg.Guards.PrivacyAllowlist.Prefixes, val)
	case "remove-prefix":
		fcfg.Guards.PrivacyAllowlist.Prefixes = removeStr(fcfg.Guards.PrivacyAllowlist.Prefixes, val)
	default:
		fatal(fmt.Errorf("unknown allowlist action %q", action))
		return
	}
	if err := guard.SaveConfigFile(cfg.DataDir, fcfg); err != nil {
		fatal(err)
		return
	}
	fmt.Printf("updated privacy_allowlist (%s %q) in %s\n", action, val, guard.ConfigFilePath(cfg.DataDir))
}

func printGuardsUsage() {
	fmt.Fprintln(os.Stdout, "usage: recalldock guards [status] [--json] [--root ABS_PATH] [--lane LANE] [--host HOST] [--gc [--dry-run]]")
	fmt.Fprintln(os.Stdout, "       recalldock guards enable | disable | reset")
	fmt.Fprintln(os.Stdout, "       recalldock guards set <rabm|continuity|privacy|verifier|retry|auto_snapshot> <value> [--host HOST] [--root ABS_PATH]")
	fmt.Fprintln(os.Stdout, "       rabm: off|observe (diagnostic only); privacy: off|warn|strict (Gateway)")
	fmt.Fprintln(os.Stdout, "       recalldock guards allowlist <add-path|remove-path|add-prefix|remove-prefix> <value>")
}
