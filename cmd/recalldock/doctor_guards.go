package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"recalldock.local/recalldock/internal/continuity"
	"recalldock.local/recalldock/internal/guard"
	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/privacy"
	"recalldock.local/recalldock/internal/privatefs"
	"recalldock.local/recalldock/internal/rabm"
	"recalldock.local/recalldock/internal/store"
	"recalldock.local/recalldock/internal/workcapture"
)

type ModuleDiagnostic struct {
	Module            string `json:"module"`
	Enabled           bool   `json:"enabled"`
	Mode              string `json:"mode"`
	Source            string `json:"source,omitempty"`
	ModelSource       string `json:"model_source,omitempty"`
	ReasonCode        string `json:"reason_code"`
	Degraded          bool   `json:"degraded"`
	DegradationReason string `json:"degradation_reason,omitempty"`
	ExitCondition     string `json:"exit_condition"`
}

type ScopeGuardStatus struct {
	Root                  string                         `json:"root"`
	InheritedFromMainRoot string                         `json:"inherited_from_main_root,omitempty"`
	Lane                  string                         `json:"lane,omitempty"`
	EnrolledContinuity    bool                           `json:"enrolled_continuity"`
	EnrollmentReason      string                         `json:"enrollment_reason"`
	UnconfirmedOps        int                            `json:"unconfirmed_ops"`
	PendingVerifyOps      int                            `json:"pending_verify_ops"`
	Warnings              []continuity.DiagnosticWarning `json:"warnings,omitempty"`
}

type RuntimeGCReport struct {
	DryRun            bool `json:"dry_run"`
	RABMSessionsSwept int  `json:"rabm_sessions_swept"`
	ContinuitySwept   int  `json:"continuity_streams_swept"`
	PrivacyWarnSwept  int  `json:"privacy_warn_files_swept"`
}

type GuardsDoctorReport struct {
	Status            string                  `json:"status"` // ok | degraded | warning | error
	DataDir           string                  `json:"data_dir"`
	StorageError      string                  `json:"storage_error,omitempty"`
	ConfigFilePath    string                  `json:"config_file_path"`
	ConfigFilePresent bool                    `json:"config_file_present"`
	MasterEnabled     bool                    `json:"master_enabled"`
	MasterSource      string                  `json:"master_source"`
	Modules           []ModuleDiagnostic      `json:"modules"`
	HostMounts        []guard.HostMountStatus `json:"host_mounts"`
	ScopeStatus       *ScopeGuardStatus       `json:"scope_status,omitempty"`
	RuntimeGC         *RuntimeGCReport        `json:"runtime_gc,omitempty"`
	HostCoverage      []privacy.CoverageRow   `json:"host_coverage"`
}

// cmdDoctorGuards implements `recalldock doctor guards [--json] [--root PATH] [--lane LANE] [--host HOST] [--gc [--dry-run]]`.
// Without `--gc`, it is 100% read-only and NEVER creates recalldock.db, operations.db, or runtime directories.
func cmdDoctorGuards(cfg store.Config, args []string) {
	jsonOut := false
	root := ""
	lane := ""
	hostFilter := ""
	runGC := false
	dryRun := false

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json":
			jsonOut = true
		case "--gc":
			runGC = true
		case "--dry-run":
			dryRun = true
		case "--root":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "error: --root requires an absolute path")
				exitFunc(1)
				return
			}
			root = strings.TrimSpace(args[i+1])
			i++
		case "--lane":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "error: --lane requires a value")
				exitFunc(1)
				return
			}
			lane = strings.TrimSpace(args[i+1])
			i++
		case "--host":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "error: --host requires a value")
				exitFunc(1)
				return
			}
			hostFilter = strings.TrimSpace(args[i+1])
			i++
		case "--help", "-h", "help":
			fmt.Fprintln(os.Stdout, "usage: recalldock doctor guards [--json] [--root ABS_PATH] [--lane EXACT_LANE] [--host dsh|antigravity|claude-code|codex|recalldock_gateway] [--gc [--dry-run]]")
			return
		default:
			fmt.Fprintf(os.Stderr, "error: unknown doctor guards argument %q\n", args[i])
			exitFunc(1)
			return
		}
	}

	if root != "" && !filepath.IsAbs(root) {
		fmt.Fprintln(os.Stderr, "error: --root must be an absolute path")
		exitFunc(1)
		return
	}

	rep := buildGuardsDoctorReport(cfg, root, lane, hostFilter)
	if runGC {
		rSwept, _ := rabm.SweepExpiredWithCap(cfg.DataDir, rabm.DefaultStateTTL, rabm.MaxCachedSessionDirs, dryRun)
		cSwept, _ := continuity.SweepStaleStreams(cfg.DataDir, continuity.DefaultStreamTTL, continuity.MaxResolvedStreams, dryRun)
		pSwept, _ := privacy.SweepExpiredWarnFiles(cfg.DataDir, 24*time.Hour, dryRun)
		rep.RuntimeGC = &RuntimeGCReport{
			DryRun:            dryRun,
			RABMSessionsSwept: rSwept,
			ContinuitySwept:   cSwept,
			PrivacyWarnSwept:  pSwept,
		}
	}

	if jsonOut {
		b, err := jsonMarshalIndent(rep, "", "  ")
		if err != nil {
			fatal(err)
			return
		}
		fmt.Println(string(b))
	} else {
		renderGuardsDoctorText(rep)
	}
	if rep.Status == "error" {
		exitFunc(1)
	}
}

func buildGuardsDoctorReport(cfg store.Config, root, lane, hostFilter string) GuardsDoctorReport {
	evalHost := hostFilter
	if evalHost == "recalldock_gateway" {
		evalHost = "gateway"
	}
	eff := guard.ResolveEffective(cfg.DataDir, evalHost, root)
	sw := eff.Switches
	overall := "ok"
	if eff.ConfigLoadError != "" {
		overall = "warning"
	}
	storageError := ""
	hasStoreDB := false
	for _, dbName := range []string{"operations.db", "recalldock.db"} {
		if _, statErr := os.Lstat(filepath.Join(cfg.DataDir, dbName)); statErr == nil {
			hasStoreDB = true
			break
		}
	}
	if hasStoreDB {
		if resolvedDir, dirErr := privatefs.DataDir(cfg.DataDir, false); dirErr != nil {
			storageError = dirErr.Error()
			overall = "error"
		} else {
			for _, dbName := range []string{"operations.db", "recalldock.db"} {
				dbFile := filepath.Join(resolvedDir, dbName)
				if _, statErr := os.Lstat(dbFile); statErr == nil {
					if permErr := privatefs.SQLiteFiles(dbFile, false); permErr != nil {
						storageError = permErr.Error()
						overall = "error"
						break
					}
				}
			}
		}
	}

	var mods []ModuleDiagnostic

	// Legacy RABM modes enable model diagnostics only.
	rabmDiag := ModuleDiagnostic{
		Module: "rabm", Mode: string(sw.RABM), Source: eff.ModuleSources["rabm"],
		ReasonCode: "OFFLINE_ONLY", ExitCondition: "Live host intervention is paused; configured modes only check model integrity.",
	}
	if sw.RABM != rabm.ModeOff {
		_, modelSrc, err := rabm.LoadModelWithOverride(eff.RABMModelPath)
		rabmDiag.ModelSource = modelSrc
		if err != nil {
			rabmDiag.Degraded = true
			rabmDiag.ReasonCode = "DEGRADED_MODEL_BUNDLE_INVALID"
			rabmDiag.DegradationReason = err.Error()
			overall = "degraded"
		}
	}
	mods = append(mods, rabmDiag)

	// 2. Continuity Guard status
	contDiag := ModuleDiagnostic{
		Module:        "continuity_guard",
		Enabled:       sw.Continuity != guard.ContinuityOff,
		Mode:          string(sw.Continuity),
		Source:        eff.ModuleSources["continuity"],
		ReasonCode:    "DISABLED_BY_CONFIG_OR_ENV",
		ExitCondition: "Gateway WAL requires explicit tools_call work_lane under the exact root.",
	}
	if sw.Continuity != guard.ContinuityOff {
		contDiag.ReasonCode = "ACTIVE_FRAMED_WAL_" + strings.ToUpper(string(sw.Continuity))
	}
	mods = append(mods, contDiag)

	// 3. Privacy Guard status
	privDiag := ModuleDiagnostic{
		Module:        "privacy_guard",
		Enabled:       sw.Privacy != guard.PrivacyOff,
		Mode:          string(sw.Privacy),
		Source:        eff.ModuleSources["privacy"],
		ReasonCode:    "DISABLED_BY_CONFIG_OR_ENV",
		ExitCondition: "warn logs credential findings to stderr; strict denies observed credentials or protected argument paths; legacy redact uses strict.",
	}
	if sw.Privacy != guard.PrivacyOff {
		privDiag.ReasonCode = "ACTIVE_OUTBOUND_AND_TRAINING_SEPARATED_" + strings.ToUpper(string(sw.Privacy))
	}
	mods = append(mods, privDiag)

	// 4. N2 Task Verifier status
	verMode := "off"
	verReason := "DISABLED_BY_CONFIG_OR_ENV"
	if sw.Verifier {
		verMode = "on_demand"
		verReason = "ON_DEMAND_WORK_CHECKPOINT"
	}
	mods = append(mods, ModuleDiagnostic{
		Module:        "task_verifier",
		Enabled:       sw.Verifier,
		Mode:          verMode,
		Source:        eff.ModuleSources["verifier"],
		ReasonCode:    verReason,
		ExitCondition: "Zero runs on ordinary Q&A; blocks premature completed checkpoint on unconfirmed crash side-effects.",
	})

	// 5. N3 Safe Retry status
	retMode := "off"
	retReason := "DISABLED_BY_CONFIG_OR_ENV"
	if sw.Retry {
		retMode = "on"
		retReason = "ACTIVE_GATEWAY_PRE_DISPATCH_AND_TRIPWIRE"
	}
	mods = append(mods, ModuleDiagnostic{
		Module:        "safe_retry",
		Enabled:       sw.Retry,
		Mode:          retMode,
		Source:        eff.ModuleSources["retry"],
		ReasonCode:    retReason,
		ExitCondition: "Only typed startup transport failures are retried; unknown tool outcomes are returned unchanged.",
	})

	// 6. Phase 2 Silent Auto-Snapshot Sidecar status
	snapEnabled := sw.AutoSnapshot
	snapMode := "off"
	snapReason := "DISABLED_BY_CONFIG_OR_ENV"
	snapExit := "Silent read-only stat poll & PatchCore anomaly/heartbeat single-slot save; zero MCP hot-path interference or cwd marker pollution."
	if sw.AutoSnapshot {
		if evalHost != "" && !workcapture.IsSupportedCaptureHost(evalHost) {
			snapEnabled = false
			snapMode = "unsupported"
			snapReason = "UNSUPPORTED_HOST_LOG_PARSER"
			snapExit = fmt.Sprintf("Host %q has no auto_snapshot log parser (supported: antigravity, dsh, claude-code, codex); sidecar fails closed with zero polling or cross-host matching.", evalHost)
		} else {
			snapMode = "sidecar"
			snapReason = "ACTIVE_GATEWAY_SIDECAR_FAIL_OPEN"
		}
	}
	mods = append(mods, ModuleDiagnostic{
		Module:        "auto_snapshot",
		Enabled:       snapEnabled,
		Mode:          snapMode,
		Source:        eff.ModuleSources["auto_snapshot"],
		ReasonCode:    snapReason,
		ExitCondition: snapExit,
	})

	// Optional read-only scope inspection (never creates DBs or dirs!)
	var scopeStat *ScopeGuardStatus
	if root != "" {
		cleanRoot := guard.CanonicalPath(root)
		st := &ScopeGuardStatus{
			Root:                  cleanRoot,
			InheritedFromMainRoot: eff.InheritedFromMainRoot,
			Lane:                  lane,
			EnrollmentReason:      "NOT_ENROLLED_NO_OPERATIONS_DB",
		}
		opsFile := filepath.Join(cfg.DataDir, "operations.db")
		var ops *opsstore.Store
		var opsErr error
		if _, err := os.Lstat(opsFile); err == nil {
			ops, opsErr = opsstore.Open(cfg.DataDir, false)
		}
		if opsErr != nil {
			st.EnrollmentReason = "OPERATIONS_DB_UNAVAILABLE"
			st.Warnings = append(st.Warnings, continuity.DiagnosticWarning{
				Code:    "OPERATIONS_DB_UNAVAILABLE",
				Message: opsErr.Error(),
			})
			if storageError == "" {
				storageError = opsErr.Error()
			}
			overall = "error"
		} else if ops != nil {
			sc, enrolled := continuity.ResolveScopeEnrollment(ops, "", "", cleanRoot, lane, false)
			enrolled = enrolled && strings.TrimSpace(lane) != ""
			st.EnrolledContinuity = enrolled
			if enrolled {
				st.Lane = sc.Lane
				st.EnrollmentReason = "ENROLLED_ACTIVE_OR_BLOCKED_WORK_LANE"
				if cs, cerr := continuity.NewFramedWALStore(cfg.DataDir, 64); cerr == nil {
					brief, _, rerr := continuity.Reconcile(context.Background(), cs, ops, sc.Root, sc.Lane)
					st.Warnings = brief.Warnings
					if rerr == nil {
						st.UnconfirmedOps = brief.UnconfirmedCount
						st.PendingVerifyOps = brief.PendingVerification
					} else if len(st.Warnings) == 0 {
						st.Warnings = []continuity.DiagnosticWarning{{Code: "WAL_UNAVAILABLE", Message: "Continuity journal could not be read."}}
					}
					if overall == "ok" && (st.UnconfirmedOps > 0 || len(st.Warnings) > 0) {
						overall = "warning"
					}
				}
			} else {
				st.EnrollmentReason = "NOT_ENROLLED_NO_ACTIVE_WORK_LANE"
			}
			_ = ops.Close()
		}
		scopeStat = st
	}

	home, _ := userHomeDir()
	mounts := guard.InspectHostHookMounts(home, cfg.DataDir, root)
	if hostFilter != "" {
		normFilter := evalHost
		var filteredMounts []guard.HostMountStatus
		for _, m := range mounts {
			if m.Host == normFilter {
				filteredMounts = append(filteredMounts, m)
			}
		}
		mounts = filteredMounts
	}

	var rows []privacy.CoverageRow
	for _, r := range privacy.VerifiedHostCoverageMatrix() {
		if hostFilter == "" || r.Host == hostFilter || (hostFilter == "gateway" && r.Host == "recalldock_gateway") {
			rows = append(rows, r)
		}
	}

	return GuardsDoctorReport{
		Status:            overall,
		DataDir:           cfg.DataDir,
		StorageError:      storageError,
		ConfigFilePath:    eff.ConfigFilePath,
		ConfigFilePresent: eff.ConfigFilePresent,
		MasterEnabled:     eff.MasterEnabled,
		MasterSource:      eff.MasterSource,
		Modules:           mods,
		HostMounts:        mounts,
		ScopeStatus:       scopeStat,
		HostCoverage:      rows,
	}
}

func renderGuardsDoctorText(rep GuardsDoctorReport) {
	fmt.Printf("RecallDock Guards Doctor: %s\n", rep.Status)
	fmt.Printf("DataDir: %s\n", rep.DataDir)
	if rep.StorageError != "" {
		fmt.Printf("Storage Error: %s\n", rep.StorageError)
	}
	fmt.Printf("Config:  %s (present=%v, master_enabled=%v, source=%s)\n\n", rep.ConfigFilePath, rep.ConfigFilePresent, rep.MasterEnabled, rep.MasterSource)

	fmt.Println("Modules:")
	for _, m := range rep.Modules {
		state := "off"
		if m.Enabled {
			state = "active"
		} else if m.Degraded {
			state = "degraded"
		}
		fmt.Printf("  [%s] %s (mode=%s, src=%s) — %s\n", state, m.Module, m.Mode, m.Source, m.ReasonCode)
		if m.DegradationReason != "" {
			fmt.Printf("    degraded: %s\n", m.DegradationReason)
		}
		fmt.Printf("    exit: %s\n", m.ExitCondition)
	}

	fmt.Println("\nConfig Intent vs Actual Host Hook Mount Status:")
	for _, hm := range rep.HostMounts {
		intent := "OFF"
		if hm.ConfigIntentOn {
			intent = "ON"
		}
		fmt.Printf("  - %-12s intent=%-3s (%s) | mount=%s (%s)\n", hm.Host, intent, hm.EffectiveSummary, hm.MountState, hm.MountDetail)
	}

	if rep.ScopeStatus != nil {
		fmt.Printf("\nScope (%s):\n", rep.ScopeStatus.Root)
		if rep.ScopeStatus.InheritedFromMainRoot != "" {
			fmt.Printf("  linked_worktree_inherited_from=%s\n", rep.ScopeStatus.InheritedFromMainRoot)
		}
		fmt.Printf("  enrolled=%v lane=%q reason=%s unconfirmed_ops=%d pending_verify=%d\n",
			rep.ScopeStatus.EnrolledContinuity, rep.ScopeStatus.Lane, rep.ScopeStatus.EnrollmentReason,
			rep.ScopeStatus.UnconfirmedOps, rep.ScopeStatus.PendingVerifyOps)
		for _, w := range rep.ScopeStatus.Warnings {
			fmt.Printf("  warning [%s]: %s\n", w.Code, w.Message)
		}
	}
	if rep.RuntimeGC != nil {
		fmt.Printf("\nRuntime GC (dry_run=%v): rabm=%d continuity=%d privacy_warn=%d\n",
			rep.RuntimeGC.DryRun, rep.RuntimeGC.RABMSessionsSwept, rep.RuntimeGC.ContinuitySwept, rep.RuntimeGC.PrivacyWarnSwept)
	}
	fmt.Printf("\nVerified Host Coverage (%d surfaces):\n", len(rep.HostCoverage))
	for _, c := range rep.HostCoverage {
		caps := make([]string, 0, len(c.Capabilities))
		for _, capItem := range c.Capabilities {
			caps = append(caps, string(capItem))
		}
		fmt.Printf("  - %s (%s) %s: [%s] (%s)\n", c.Host, c.HostVersion, c.Surface, strings.Join(caps, ","), c.Evidence)
	}
}
