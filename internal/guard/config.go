package guard

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"time"

	"recalldock.local/recalldock/internal/continuity"
	"recalldock.local/recalldock/internal/project"
	"recalldock.local/recalldock/internal/rabm"
)

const GuardsConfigFilename = "guards.json"

type ModuleToggle struct {
	Enabled bool   `json:"enabled"`
	Mode    string `json:"mode,omitempty"`
}

type BoolToggle struct {
	Enabled bool `json:"enabled"`
}

// AutoSnapshotConfig controls the Phase 2 silent sidecar deterministic snapshot
// observer in `gateway serve`. Enabled by default; zero MCP request-path impact.
type AutoSnapshotConfig struct {
	Enabled            bool    `json:"enabled"`
	PollIntervalMs     int     `json:"poll_interval_ms,omitempty"`
	CooldownMs         int     `json:"cooldown_ms,omitempty"`
	HeartbeatMs        int     `json:"heartbeat_ms,omitempty"`
	AnomalyThreshold   float64 `json:"anomaly_threshold,omitempty"`
	ExitFlushTimeoutMs int     `json:"exit_flush_timeout_ms,omitempty"`
}

type GuardsModulesConfig struct {
	RABM         ModuleToggle       `json:"rabm"`
	Continuity   ModuleToggle       `json:"continuity"`
	Privacy      ModuleToggle       `json:"privacy"`
	Verifier     BoolToggle         `json:"verifier"`
	Retry        BoolToggle         `json:"retry"`
	AutoSnapshot AutoSnapshotConfig `json:"auto_snapshot"`
}

type HostGuardOverride struct {
	Enabled      *bool  `json:"enabled,omitempty"`
	RABM         string `json:"rabm,omitempty"`
	Continuity   string `json:"continuity,omitempty"`
	Privacy      string `json:"privacy,omitempty"`
	Verifier     *bool  `json:"verifier,omitempty"`
	Retry        *bool  `json:"retry,omitempty"`
	AutoSnapshot *bool  `json:"auto_snapshot,omitempty"`
}

type PrivacyAllowlist struct {
	Paths    []string `json:"paths,omitempty"`
	Prefixes []string `json:"prefixes,omitempty"`
}

type ProjectGuardOverride struct {
	Enabled          *bool             `json:"enabled,omitempty"`
	RABM             string            `json:"rabm,omitempty"`
	Continuity       string            `json:"continuity,omitempty"`
	Privacy          string            `json:"privacy,omitempty"`
	Verifier         *bool             `json:"verifier,omitempty"`
	Retry            *bool             `json:"retry,omitempty"`
	AutoSnapshot     *bool             `json:"auto_snapshot,omitempty"`
	PrivacyAllowlist *PrivacyAllowlist `json:"privacy_allowlist,omitempty"`
}

type GuardsSection struct {
	Enabled          bool                            `json:"enabled"`
	RABMModelPath    string                          `json:"rabm_model_path,omitempty"`
	Modules          GuardsModulesConfig             `json:"modules"`
	Hosts            map[string]HostGuardOverride    `json:"hosts,omitempty"`
	Projects         map[string]ProjectGuardOverride `json:"projects,omitempty"`
	PrivacyAllowlist PrivacyAllowlist                `json:"privacy_allowlist"`
}

type GuardsFileConfig struct {
	Guards GuardsSection `json:"guards"`
}

// DefaultFileConfig returns the recommended local default configuration (§2.1):
// enabled by default with per-host safety tiers and test-fixture allowlist.
func DefaultFileConfig() GuardsFileConfig {
	return GuardsFileConfig{
		Guards: GuardsSection{
			Enabled: true,
			Modules: GuardsModulesConfig{
				RABM:         ModuleToggle{Mode: "off"},
				Continuity:   ModuleToggle{Enabled: true, Mode: "strict"},
				Privacy:      ModuleToggle{Enabled: true, Mode: "warn"},
				Verifier:     BoolToggle{Enabled: true},
				Retry:        BoolToggle{Enabled: true},
				AutoSnapshot: AutoSnapshotConfig{Enabled: true},
			},
			Hosts: map[string]HostGuardOverride{},
			PrivacyAllowlist: PrivacyAllowlist{
				Prefixes: []string{"sk-test-", "example_"},
			},
		},
	}
}

// CanonicalPath resolves symlinks (including deepest existing ancestor when leaf
// does not exist yet), cleans path separators, and normalizes Windows drive case.
func CanonicalPath(p string) string {
	return continuity.CanonicalRoot(p)
}

func ConfigFilePath(dataDir string) string {
	d := strings.TrimSpace(dataDir)
	if d == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			d = filepath.Join(home, ".recalldock")
		}
	}
	if d == "" {
		return ""
	}
	return filepath.Join(CanonicalPath(d), GuardsConfigFilename)
}

// LoadConfigFile reads `<dataDir>/guards.json` strictly read-only (never creating
// files or directories if absent). If absent, it returns (DefaultFileConfig(), false, nil).
func LoadConfigFile(dataDir string) (GuardsFileConfig, bool, error) {
	def := DefaultFileConfig()
	cfgPath := ConfigFilePath(dataDir)
	if cfgPath == "" {
		return def, false, nil
	}
	info, err := os.Lstat(cfgPath)
	if errors.Is(err, os.ErrNotExist) {
		return def, false, nil
	}
	if err != nil {
		return def, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return def, true, errors.New("guards.json must be a regular non-symlink file")
	}
	if info.Size() > 256*1024 {
		return def, true, errors.New("guards.json exceeds 256 KiB limit")
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return def, true, err
	}
	merged := DefaultFileConfig()
	if err := json.Unmarshal(raw, &merged); err != nil {
		return def, true, fmt.Errorf("parse guards.json: %w", err)
	}
	normalizeLoadedConfig(&merged)
	return merged, true, nil
}

func normalizeLoadedConfig(c *GuardsFileConfig) {
	privacyMode := func(mode string) string {
		if strings.EqualFold(strings.TrimSpace(mode), "redact") {
			return "strict"
		}
		return mode
	}
	c.Guards.Modules.Privacy.Mode = privacyMode(c.Guards.Modules.Privacy.Mode)
	if c.Guards.Hosts == nil {
		c.Guards.Hosts = map[string]HostGuardOverride{}
	}
	for host, override := range c.Guards.Hosts {
		override.Privacy = privacyMode(override.Privacy)
		c.Guards.Hosts[host] = override
	}
	if len(c.Guards.Projects) > 0 {
		normProjects := make(map[string]ProjectGuardOverride, len(c.Guards.Projects))
		for k, v := range c.Guards.Projects {
			ck := CanonicalPath(k)
			if ck != "" {
				v.Privacy = privacyMode(v.Privacy)
				normProjects[ck] = v
			}
		}
		c.Guards.Projects = normProjects
	}
}

// SaveConfigFile atomically writes `<dataDir>/guards.json` with 0600 permissions,
// rejecting linked or special files and normalizing project root keys.
func SaveConfigFile(dataDir string, cfg GuardsFileConfig) error {
	cfgPath := ConfigFilePath(dataDir)
	if cfgPath == "" || !filepath.IsAbs(cfgPath) {
		return errors.New("SaveConfigFile requires an absolute dataDir")
	}
	normalizeLoadedConfig(&cfg)
	if err := ValidateConfig(cfg); err != nil {
		return err
	}
	dir := filepath.Dir(cfgPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	dInfo, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if dInfo.Mode()&os.ModeSymlink != 0 || !dInfo.IsDir() {
		return errors.New("dataDir must not be a symlink")
	}
	if err := checkConfigOverwrite(cfgPath); err != nil {
		return err
	}

	body, err := marshalConfigPreservingUnknown(cfgPath, cfg)
	if err != nil {
		return err
	}
	body = append(body, '\n')

	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := fmt.Sprintf("%s.tmp.%d.%s", cfgPath, os.Getpid(), hex.EncodeToString(rnd[:]))
	tf, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := tf.Write(body)
	serr := tf.Sync()
	cerr := tf.Close()
	if werr != nil || serr != nil || cerr != nil {
		_ = os.Remove(tmpPath)
		return errors.Join(werr, serr, cerr)
	}
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 4
	}
	var renErr error
	for i := 0; i < attempts; i++ {
		if renErr = checkConfigOverwrite(cfgPath); renErr != nil {
			break
		}
		if renErr = os.Rename(tmpPath, cfgPath); renErr == nil {
			break
		}
		if i+1 < attempts {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if renErr != nil {
		_ = os.Remove(tmpPath)
		return renErr
	}
	if runtime.GOOS != "windows" {
		if df, derr := os.Open(dir); derr == nil {
			_ = df.Sync()
			_ = df.Close()
		}
	}
	return nil
}

// Preserve values outside the typed schema. Known settings absent from the
// new document stay deleted, including entries removed from override maps.
func marshalConfigPreservingUnknown(path string, cfg GuardsFileConfig) ([]byte, error) {
	next, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(path); err == nil && info.Size() > 256*1024 {
		return nil, errors.New("guards.json exceeds 256 KiB limit")
	}
	previous, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return json.MarshalIndent(cfg, "", "  ")
	}
	if err != nil {
		return nil, err
	}
	if !json.Valid(previous) {
		// Explicit reset can repair a malformed document; regular mutations
		// already require a successful LoadConfigFile.
		return json.MarshalIndent(cfg, "", "  ")
	}
	merged := mergeGuardJSON(previous, next, reflect.TypeFor[GuardsFileConfig]())
	return json.MarshalIndent(json.RawMessage(merged), "", "  ")
}

func mergeGuardJSON(previous, next json.RawMessage, schema reflect.Type) json.RawMessage {
	if schema.Kind() == reflect.Pointer {
		schema = schema.Elem()
	}
	if schema.Kind() != reflect.Struct && schema.Kind() != reflect.Map {
		return next
	}
	var old, current map[string]json.RawMessage
	if len(previous) == 0 || json.Unmarshal(previous, &old) != nil || len(old) == 0 {
		return next
	}
	if len(next) > 0 && json.Unmarshal(next, &current) != nil {
		return next
	}
	if current == nil {
		current = make(map[string]json.RawMessage)
	}
	if schema.Kind() == reflect.Struct {
		fields := make(map[string]reflect.Type, schema.NumField())
		for i := 0; i < schema.NumField(); i++ {
			f := schema.Field(i)
			fields[strings.SplitN(f.Tag.Get("json"), ",", 2)[0]] = f.Type
		}
		for key, value := range old {
			shape, known := fields[key]
			if !known {
				current[key] = value
				continue
			}
			if combined := mergeGuardJSON(value, current[key], shape); len(combined) > 0 {
				current[key] = combined
			}
		}
	} else {
		for key, value := range old {
			if schema.Elem() == reflect.TypeFor[ProjectGuardOverride]() {
				key = CanonicalPath(key)
			}
			if combined := mergeGuardJSON(value, current[key], schema.Elem()); len(combined) > 0 {
				current[key] = combined
			}
		}
	}
	if len(current) == 0 && len(next) == 0 {
		return nil
	}
	raw, _ := json.Marshal(current)
	return raw
}

func checkConfigOverwrite(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("refusing to overwrite non-regular guards.json")
	}
	single, err := configHasOneLink(path, info)
	if err != nil {
		return err
	}
	if !single {
		return errors.New("refusing to overwrite multiply-linked guards.json")
	}
	return nil
}

func ValidateConfig(cfg GuardsFileConfig) error {
	if _, ok := parseRABMModeString(cfg.Guards.Modules.RABM.Mode, true); !ok && cfg.Guards.Modules.RABM.Mode != "" {
		return fmt.Errorf("invalid rabm mode %q (want off|shadow|nudge|adaptive)", cfg.Guards.Modules.RABM.Mode)
	}
	if _, ok := parseContinuityModeString(cfg.Guards.Modules.Continuity.Mode, true); !ok && cfg.Guards.Modules.Continuity.Mode != "" {
		return fmt.Errorf("invalid continuity mode %q (want off|on|strict)", cfg.Guards.Modules.Continuity.Mode)
	}
	if _, ok := parsePrivacyModeString(cfg.Guards.Modules.Privacy.Mode, true); !ok && cfg.Guards.Modules.Privacy.Mode != "" {
		return fmt.Errorf("invalid privacy mode %q (want off|warn|redact|strict)", cfg.Guards.Modules.Privacy.Mode)
	}
	if cfg.Guards.Modules.AutoSnapshot.AnomalyThreshold < 0 || cfg.Guards.Modules.AutoSnapshot.AnomalyThreshold > 1 {
		return fmt.Errorf("invalid auto_snapshot anomaly_threshold %v (want 0..1)", cfg.Guards.Modules.AutoSnapshot.AnomalyThreshold)
	}
	for h, ov := range cfg.Guards.Hosts {
		if ov.RABM != "" {
			if _, ok := parseRABMModeString(ov.RABM, true); !ok {
				return fmt.Errorf("host %s: invalid rabm mode %q", h, ov.RABM)
			}
		}
		if ov.Continuity != "" {
			if _, ok := parseContinuityModeString(ov.Continuity, true); !ok {
				return fmt.Errorf("host %s: invalid continuity mode %q", h, ov.Continuity)
			}
		}
		if ov.Privacy != "" {
			if _, ok := parsePrivacyModeString(ov.Privacy, true); !ok {
				return fmt.Errorf("host %s: invalid privacy mode %q", h, ov.Privacy)
			}
		}
	}
	return nil
}

func normalizeHostAlias(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "recalldock_gateway" {
		return "gateway"
	}
	return h
}

func parseRABMModeString(raw string, enabled bool) (rabm.Mode, bool) {
	if !enabled {
		return rabm.ModeOff, true
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "0", "false", "disabled":
		return rabm.ModeOff, true
	case "observe", "shadow":
		return rabm.ModeObserve, true
	case "nudge", "remind", "adaptive", "gate", "on", "1", "true":
		return rabm.ModeObserve, true
	default:
		return rabm.ModeOff, false
	}
}

func parseContinuityModeString(raw string, enabled bool) (ContinuityMode, bool) {
	if !enabled {
		return ContinuityOff, true
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "0", "false", "disabled":
		return ContinuityOff, true
	case "on", "1", "true", "active", "enabled", "warn":
		return ContinuityActive, true
	case "strict", "require_durable":
		return ContinuityStrict, true
	default:
		return ContinuityOff, false
	}
}

func parsePrivacyModeString(raw string, enabled bool) (PrivacyMode, bool) {
	if !enabled {
		return PrivacyOff, true
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "0", "false", "disabled":
		return PrivacyOff, true
	case "warn", "warning", "alert":
		return PrivacyWarn, true
	case "redact", "mask", "strict", "deny", "on", "1", "true":
		return PrivacyStrict, true
	default:
		return PrivacyOff, false
	}
}

func parseBoolEnv(raw string) (val bool, set bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "on", "yes", "enabled":
		return true, true
	case "0", "false", "off", "no", "disabled":
		return false, true
	default:
		return false, false
	}
}

type EffectiveConfig struct {
	Switches              RuntimeSwitches    `json:"switches"`
	AutoSnapshot          AutoSnapshotConfig `json:"auto_snapshot"`
	MasterEnabled         bool               `json:"master_enabled"`
	MasterSource          string             `json:"master_source"` // env | project | host | config_file | default
	ConfigFilePresent     bool               `json:"config_file_present"`
	ConfigFilePath        string             `json:"config_file_path"`
	ConfigLoadError       string             `json:"config_load_error,omitempty"`
	RABMModelPath         string             `json:"rabm_model_path,omitempty"`
	CanonicalCWD          string             `json:"canonical_cwd,omitempty"`
	InheritedFromMainRoot string             `json:"inherited_from_main_root,omitempty"`
	Allowlist             PrivacyAllowlist   `json:"privacy_allowlist"`
	ModuleSources         map[string]string  `json:"module_sources"`
}

// ResolveEffective computes the active RuntimeSwitches and PrivacyAllowlist
// using strict precedence (§2):
//  1. Temporary environment variables (RECALLDOCK_GUARDS / RECALLDOCK_GUARDS_* / RECALLDOCK_EXPERIMENTAL_*)
//  2. Per-project override (canonical root; linked worktrees inherit main repo allowlist & unoverridden switches)
//  3. Per-host override (claude-code/codex/gateway/antigravity/dsh)
//  4. Global default / guards.json
func ResolveEffective(dataDir, host, cwd string) EffectiveConfig {
	// Fast path for emergency master kill switch: zero file I/O when RECALLDOCK_GUARDS=off!
	if masterEnv, ok := parseBoolEnv(os.Getenv("RECALLDOCK_GUARDS")); ok && !masterEnv {
		return EffectiveConfig{
			Switches:       RuntimeSwitches{RABM: rabm.ModeOff, Continuity: ContinuityOff, Privacy: PrivacyOff, Verifier: false, Retry: false, AutoSnapshot: false},
			AutoSnapshot:   AutoSnapshotConfig{Enabled: false},
			MasterEnabled:  false,
			MasterSource:   "env",
			ConfigFilePath: ConfigFilePath(dataDir),
			ModuleSources: map[string]string{
				"rabm": "env_master_off", "continuity": "env_master_off",
				"privacy": "env_master_off", "verifier": "env_master_off", "retry": "env_master_off",
				"auto_snapshot": "env_master_off",
			},
		}
	}

	fcfg, exists, loadErr := LoadConfigFile(dataDir)
	if loadErr != nil {
		fmt.Fprintf(os.Stderr, "[recalldock guard] config warning (%s): %v; falling back to safe defaults\n", ConfigFilePath(dataDir), loadErr)
	}

	masterSrc := "default"
	if exists && loadErr == nil {
		masterSrc = "config_file"
	}
	masterEnabled := fcfg.Guards.Enabled

	rabmMode, _ := parseRABMModeString(fcfg.Guards.Modules.RABM.Mode, fcfg.Guards.Modules.RABM.Enabled)
	contMode, _ := parseContinuityModeString(fcfg.Guards.Modules.Continuity.Mode, fcfg.Guards.Modules.Continuity.Enabled)
	privMode, _ := parsePrivacyModeString(fcfg.Guards.Modules.Privacy.Mode, fcfg.Guards.Modules.Privacy.Enabled)
	verOn := fcfg.Guards.Modules.Verifier.Enabled
	retOn := fcfg.Guards.Modules.Retry.Enabled
	autoSnapCfg := fcfg.Guards.Modules.AutoSnapshot
	autoSnapOn := autoSnapCfg.Enabled

	modSrc := map[string]string{
		"rabm": masterSrc, "continuity": masterSrc, "privacy": masterSrc, "verifier": masterSrc, "retry": masterSrc, "auto_snapshot": masterSrc,
	}
	allow := PrivacyAllowlist{
		Paths:    append([]string(nil), fcfg.Guards.PrivacyAllowlist.Paths...),
		Prefixes: append([]string(nil), fcfg.Guards.PrivacyAllowlist.Prefixes...),
	}

	// Layer 3: Host override
	hKey := normalizeHostAlias(host)
	if hKey != "" {
		if hov, ok := fcfg.Guards.Hosts[hKey]; ok {
			if hov.Enabled != nil {
				masterEnabled = *hov.Enabled
				masterSrc = "host"
			}
			if hov.RABM != "" {
				if m, ok := parseRABMModeString(hov.RABM, true); ok {
					rabmMode = m
					modSrc["rabm"] = "host"
				}
			}
			if hov.Continuity != "" {
				if m, ok := parseContinuityModeString(hov.Continuity, true); ok {
					contMode = m
					modSrc["continuity"] = "host"
				}
			}
			if hov.Privacy != "" {
				if m, ok := parsePrivacyModeString(hov.Privacy, true); ok {
					privMode = m
					modSrc["privacy"] = "host"
				}
			}
			if hov.Verifier != nil {
				verOn = *hov.Verifier
				modSrc["verifier"] = "host"
			}
			if hov.Retry != nil {
				retOn = *hov.Retry
				modSrc["retry"] = "host"
			}
			if hov.AutoSnapshot != nil {
				autoSnapOn = *hov.AutoSnapshot
				modSrc["auto_snapshot"] = "host"
			}
		}
	}

	// Layer 2: Project override (canonical root + linked git worktree inheritance from main checkout)
	canonCWD := CanonicalPath(cwd)
	inheritedMain := ""
	applyProj := func(pov ProjectGuardOverride, srcLabel string) {
		if pov.Enabled != nil {
			masterEnabled = *pov.Enabled
			masterSrc = srcLabel
		}
		if pov.RABM != "" {
			if m, ok := parseRABMModeString(pov.RABM, true); ok {
				rabmMode = m
				modSrc["rabm"] = srcLabel
			}
		}
		if pov.Continuity != "" {
			if m, ok := parseContinuityModeString(pov.Continuity, true); ok {
				contMode = m
				modSrc["continuity"] = srcLabel
			}
		}
		if pov.Privacy != "" {
			if m, ok := parsePrivacyModeString(pov.Privacy, true); ok {
				privMode = m
				modSrc["privacy"] = srcLabel
			}
		}
		if pov.Verifier != nil {
			verOn = *pov.Verifier
			modSrc["verifier"] = srcLabel
		}
		if pov.Retry != nil {
			retOn = *pov.Retry
			modSrc["retry"] = srcLabel
		}
		if pov.AutoSnapshot != nil {
			autoSnapOn = *pov.AutoSnapshot
			modSrc["auto_snapshot"] = srcLabel
		}
		if pov.PrivacyAllowlist != nil {
			allow.Paths = mergeUniqueStrings(allow.Paths, pov.PrivacyAllowlist.Paths)
			allow.Prefixes = mergeUniqueStrings(allow.Prefixes, pov.PrivacyAllowlist.Prefixes)
		}
	}

	if canonCWD != "" && len(fcfg.Guards.Projects) > 0 {
		// Check if canonCWD is a linked worktree of a configured main checkout first
		if isWT, mainRoot := project.IsLinkedWorktree(canonCWD); isWT && mainRoot != "" {
			canonMain := CanonicalPath(mainRoot)
			if mainOv, ok := matchProjectOverride(fcfg.Guards.Projects, canonMain); ok {
				inheritedMain = canonMain
				applyProj(mainOv, "worktree_inherited")
			}
		}
		// Exact/containing worktree project override takes priority over inherited main checkout
		if wtOv, ok := matchProjectOverride(fcfg.Guards.Projects, canonCWD); ok {
			applyProj(wtOv, "project")
		}
	}

	// Master enabled check from config/host/project before per-module env overrides
	if masterEnv, ok := parseBoolEnv(os.Getenv("RECALLDOCK_GUARDS")); ok && masterEnv {
		masterEnabled = true
		masterSrc = "env"
	}

	if !masterEnabled {
		rabmMode = rabm.ModeOff
		contMode = ContinuityOff
		privMode = PrivacyOff
		verOn = false
		retOn = false
		autoSnapOn = false
	}

	// Layer 1: Module-specific temporary environment overrides (highest priority)
	if raw := firstNonEmptyEnv("RECALLDOCK_GUARDS_RABM", "RECALLDOCK_EXPERIMENTAL_RABM"); raw != "" {
		if m, ok := parseRABMModeString(raw, true); ok {
			rabmMode = m
			modSrc["rabm"] = "env"
		}
	}
	if raw := firstNonEmptyEnv("RECALLDOCK_GUARDS_CONTINUITY", "RECALLDOCK_EXPERIMENTAL_CONTINUITY"); raw != "" {
		if m, ok := parseContinuityModeString(raw, true); ok {
			contMode = m
			modSrc["continuity"] = "env"
		}
	}
	if raw := firstNonEmptyEnv("RECALLDOCK_GUARDS_PRIVACY", "RECALLDOCK_EXPERIMENTAL_PRIVACY"); raw != "" {
		if m, ok := parsePrivacyModeString(raw, true); ok {
			privMode = m
			modSrc["privacy"] = "env"
		}
	}
	if v, ok := parseBoolEnv(os.Getenv("RECALLDOCK_GUARDS_VERIFIER")); ok {
		verOn = v
		modSrc["verifier"] = "env"
	}
	if v, ok := parseBoolEnv(os.Getenv("RECALLDOCK_GUARDS_RETRY")); ok {
		retOn = v
		modSrc["retry"] = "env"
	}
	if v, ok := parseBoolEnv(os.Getenv("RECALLDOCK_GUARDS_AUTO_SNAPSHOT")); ok {
		autoSnapOn = v
		modSrc["auto_snapshot"] = "env"
	}
	autoSnapCfg.Enabled = autoSnapOn

	var loadErrStr string
	if loadErr != nil {
		loadErrStr = loadErr.Error()
	}
	return EffectiveConfig{
		Switches: RuntimeSwitches{
			RABM:         rabmMode,
			Continuity:   contMode,
			Privacy:      privMode,
			Verifier:     verOn,
			Retry:        retOn,
			AutoSnapshot: autoSnapOn,
		},
		AutoSnapshot:          autoSnapCfg,
		MasterEnabled:         masterEnabled,
		MasterSource:          masterSrc,
		ConfigFilePresent:     exists,
		ConfigFilePath:        ConfigFilePath(dataDir),
		ConfigLoadError:       loadErrStr,
		RABMModelPath:         fcfg.Guards.RABMModelPath,
		CanonicalCWD:          canonCWD,
		InheritedFromMainRoot: inheritedMain,
		Allowlist:             allow,
		ModuleSources:         modSrc,
	}
}

func matchProjectOverride(projects map[string]ProjectGuardOverride, canonDir string) (ProjectGuardOverride, bool) {
	if ov, ok := projects[canonDir]; ok {
		return ov, true
	}
	// Longest-prefix containing directory match
	keys := make([]string, 0, len(projects))
	for k := range projects {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	slashDir := strings.TrimSuffix(filepath.ToSlash(canonDir), "/")
	if runtime.GOOS == "windows" {
		slashDir = strings.ToLower(slashDir)
	}
	for _, k := range keys {
		sk := strings.TrimSuffix(filepath.ToSlash(k), "/")
		if runtime.GOOS == "windows" {
			sk = strings.ToLower(sk)
		}
		if sk != "" && (slashDir == sk || strings.HasPrefix(slashDir, sk+"/")) {
			return projects[k], true
		}
	}
	return ProjectGuardOverride{}, false
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func mergeUniqueStrings(base, extra []string) []string {
	out := append([]string(nil), base...)
	for _, item := range extra {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		exists := false
		for _, b := range out {
			if b == item {
				exists = true
				break
			}
		}
		if !exists {
			out = append(out, item)
		}
	}
	return out
}

// IsProtectedGuardConfigMutation blocks AI tools from rewriting/deleting
// RecallDock's own `guards.json` to self-unlock runtime protections (§2.2).
func IsProtectedGuardConfigMutation(dataDir, cwd string, args map[string]any) bool {
	cfgPath := ConfigFilePath(dataDir)
	for _, target := range extractTargetPaths(cwd, args) {
		if samePath(target, cfgPath) {
			return true
		}
	}
	for _, key := range []string{"command", "CommandLine", "cmd"} {
		cmd, _ := args[key].(string)
		fields := strings.Fields(cmd)
		if len(fields) < 3 {
			continue
		}
		program := strings.ReplaceAll(strings.Trim(fields[0], `"'`), "\\", "/")
		if exe := strings.TrimSuffix(filepath.Base(program), ".exe"); exe != "recalldock" || fields[1] != "guards" {
			continue
		}
		switch fields[2] {
		case "disable", "off", "set", "allowlist", "reset":
			return true
		}
	}
	return false
}
