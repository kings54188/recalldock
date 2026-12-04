package rabm

import (
	"fmt"
	"math"
	"strings"
)

const (
	MinStatisticalSteps       = 8
	MaxStopContinuesPerTurn   = 1
	MaxStopContinuesTotal     = 2
	MaxActivationSnippetChars = 900
)

type PendingCall struct {
	CallID     string     `json:"call_id"`
	ToolName   string     `json:"tool_name"`
	Normalized *StepEvent `json:"normalized,omitempty"`
}

type SessionState struct {
	Host              string          `json:"host"`
	SessionID         string          `json:"session_id"`
	UpdatedAtUnix     int64           `json:"updated_at_unix"`
	CorruptRecoveries int             `json:"corrupt_recoveries,omitempty"`
	ContextReady      bool            `json:"context_ready"`   // True ONLY when RecallDock context was queried/injected or project is unbound
	LocalDocsRead     bool            `json:"local_docs_read"` // True ONLY after non-error read of AGENTS.md/CLAUDE.md in PostToolUse
	ActivatedR0A      bool            `json:"activated_r0a"`
	ActivatedToolHint map[string]bool `json:"activated_tool_hint,omitempty"`

	Win16              []StepEvent     `json:"win16"`
	Out8               []int           `json:"out8"`
	SeenReadTargets    map[string]bool `json:"seen_read_targets"`
	StepsSinceProgress float64         `json:"steps_since_progress"`
	ReadonlyStreak     int             `json:"readonly_streak"`
	SameErrStreak      int             `json:"same_err_streak"`
	LastErrSig         string          `json:"last_err_sig,omitempty"`
	StepIdx            int             `json:"step_idx"`

	// Deterministic counters for Plan-GUI churn & unverified errors
	ConsecPlanChurn     int  `json:"consec_plan_churn"`
	ConsecSpawnNoProg   int  `json:"consec_spawn_no_prog"`
	UnverifiedToolError bool `json:"unverified_tool_error"`
	StopContinueTurn    int  `json:"stop_continue_turn"`
	StopContinueTotal   int  `json:"stop_continue_total"`

	// Detector streaming buffers
	B4bEWMA  float64   `json:"b4b_ewma"`
	B4cPrevZ []float64 `json:"b4c_prev_z,omitempty"`
	LastB5   float64   `json:"last_b5"`

	// Graduated intervention & deferred PreTool delivery (for hosts whose PostToolUse output is ignored)
	InterventionLevel int                    `json:"intervention_level"` // 0..3
	ActiveReason      string                 `json:"active_reason,omitempty"`
	CooldownRemaining int                    `json:"cooldown_remaining"`
	HealthyRecovery   int                    `json:"healthy_recovery"`
	PromptedCounts    map[string]int         `json:"prompted_counts"`
	PendingActivation string                 `json:"pending_activation,omitempty"`
	PendingGuidance   string                 `json:"pending_guidance,omitempty"`
	PendingCalls      map[string]PendingCall `json:"pending_calls,omitempty"`
	L3BlockedSigs     map[string]bool        `json:"l3_blocked_sigs,omitempty"`
	L3TrialUnlocked   bool                   `json:"l3_trial_unlocked,omitempty"`

	// Telemetry counters for evaluation
	TotalNudges int `json:"total_nudges"`
	TotalBlocks int `json:"total_blocks"`
}

func NewSessionState(host, sessionID string) *SessionState {
	st := &SessionState{
		Host:      host,
		SessionID: sessionID,
		Win16:     make([]StepEvent, 0, 16),
		Out8:      make([]int, 0, 8),
	}
	st.ensureMaps()
	return st
}

func (s *SessionState) ensureMaps() {
	if s.SeenReadTargets == nil {
		s.SeenReadTargets = make(map[string]bool, 16)
	}
	if s.PromptedCounts == nil {
		s.PromptedCounts = make(map[string]int, 8)
	}
	if s.ActivatedToolHint == nil {
		s.ActivatedToolHint = make(map[string]bool, 4)
	}
	if s.PendingCalls == nil {
		s.PendingCalls = make(map[string]PendingCall, 4)
	}
	if s.L3BlockedSigs == nil {
		s.L3BlockedSigs = make(map[string]bool, 4)
	}
}

// HandleCompact resets ContextReady / ActivatedR0A / LocalDocsRead upon host
// context compaction (DSH compaction/end, Claude Code / Codex PreCompact)
// without clearing Continuity WAL or sliding-window loop state, so subsequent
// edits on protected files re-activate R0-A context reminders if needed.
func HandleCompact(st *SessionState) {
	if st == nil {
		return
	}
	st.ensureMaps()
	st.ContextReady = false
	st.ActivatedR0A = false
	st.LocalDocsRead = false
	st.ActivatedToolHint = make(map[string]bool, 4)
}

// ContextLookup supplies bounded verified knowledge and active Work summaries
// for an already-bound project without creating circular package imports.
type ContextLookup func(cwd, targetHint, toolCat string) (bound bool, snippet string)

type PreToolOutcome struct {
	Allow   bool   `json:"allow"`
	Message string `json:"message,omitempty"`
	Level   int    `json:"level"`
	Reason  string `json:"reason,omitempty"`
}

type PostToolOutcome struct {
	BlockResult bool       `json:"block_result,omitempty"`
	Message     string     `json:"message,omitempty"`
	Level       int        `json:"level"`
	Reason      string     `json:"reason,omitempty"`
	Scores      StepScores `json:"scores"`
}

type StopOutcome struct {
	Continue bool   `json:"continue"`
	Message  string `json:"message,omitempty"`
}

// HandlePreTool runs before a tool executes:
// 1) Records call arguments by callID so PostToolUse can correlate if needed.
// 2) Checks R0-A demand-driven context activation (never denies, fires at most once when bound project has real relevant constraints/Work).
// 3) Checks L3 temporary side-effect gate (ONLY in ModeAdaptive, ONLY when deterministic repeated non-progressing side-effect invariants hold, and NEVER blocks read-only diagnostics or RecallDock tools).
// 4) Delivers any buffered guidance from a prior PostToolUse when the host requires PreTool delivery.
func HandlePreTool(mode Mode, st *SessionState, callID, cwd, toolName string, args map[string]any, lookup ContextLookup, deliverPending bool) PreToolOutcome {
	st.ensureMaps()
	ev := NormalizeToolCall(toolName, args, false, "", 0)
	if callID != "" {
		if len(st.PendingCalls) > 32 {
			// Bound map size in pathological parallel batches
			for k := range st.PendingCalls {
				delete(st.PendingCalls, k)
				break
			}
		}
		evSnap := ev
		st.PendingCalls[callID] = PendingCall{CallID: callID, ToolName: toolName, Normalized: &evSnap}
	}
	// Gap A Fix: NEVER mark ContextReady in PreToolUse before knowing whether the
	// read succeeded (!isError), and NEVER let static AGENTS.md/CLAUDE.md suppress
	// RecallDock-specific active Work or memory constraints!

	var notes []string
	if deliverPending && st.PendingGuidance != "" {
		notes = append(notes, st.PendingGuidance)
		st.PendingGuidance = ""
	}

	if mode == ModeOff || mode == ModeObserve {
		return PreToolOutcome{Allow: true}
	}

	// R0-A: Demand-driven adaptive activation of verified project constraints / Work / tool capability routing.
	// Never blocks; never triggers on ordinary Q&A, unbound directories, or when agent already queried RecallDock.
	isMutatingOrExternal := !ev.IsReadOnlyDiag && (ev.ToolCat == "edit" || ev.ToolCat == "bash_exec" || ev.ToolCat == "gui_browser" || ev.ToolCat == "other")
	if lookup != nil && ((!st.ContextReady && !st.ActivatedR0A && isMutatingOrExternal) || (ev.ToolCat == "gui_browser" && !st.ActivatedToolHint[ev.ToolCat])) {
		bound, snippet := lookup(cwd, ev.TargetHint, ev.ToolCat)
		if bound && strings.TrimSpace(snippet) != "" {
			trimmed := strings.TrimSpace(snippet)
			if len(trimmed) > MaxActivationSnippetChars {
				trimmed = trimmed[:MaxActivationSnippetChars] + "..."
			}
			if ev.ToolCat == "gui_browser" && !st.ActivatedToolHint[ev.ToolCat] {
				st.ActivatedToolHint[ev.ToolCat] = true
			}
			st.ActivatedR0A = true
			st.ContextReady = true
			st.TotalNudges++
			r0Msg := "[RecallDock Relevant Context] " + trimmed
			notes = append(notes, r0Msg)
		} else {
			// Either unbound directory or bound project with zero RecallDock records -> cache ready
			st.ContextReady = true
		}
	}

	// L3 Controlled Temporary Side-Effect Gate (ModeAdaptive only; read-only diagnostics & RecallDock ALWAYS allowed)
	if mode == ModeAdaptive && st.InterventionLevel >= 3 && !ev.IsReadOnlyDiag && ev.ToolCat != "recalldock" {
		// If a distinct non-read-only repair action (`chmod`/`mkdir`/`rm`/script fix) succeeded
		// during L3, allow a single verification re-run to avoid troubleshooting deadlocks!
		if !st.L3TrialUnlocked && st.shouldBlockAtL3(ev) {
			st.L3BlockedSigs[ev.ExactSig] = true
			st.TotalBlocks++
			msg := fmt.Sprintf("[RecallDock L3 Gate:%s] Repeated non-progressing side-effect (%s) remains blocked at L3 (read-only checks alone do not unlock identical failing commands). Apply a concrete fix (file edit or distinct repair command) before re-running, or use read-only diagnostics / `work_checkpoint` to record a blocker.",
				st.ActiveReason, ev.ToolName)
			return PreToolOutcome{
				Allow:   false,
				Message: msg,
				Level:   3,
				Reason:  st.ActiveReason,
			}
		}
	}

	return PreToolOutcome{
		Allow:   true,
		Message: strings.Join(notes, "\n"),
		Level:   st.InterventionLevel,
		Reason:  st.ActiveReason,
	}
}

// hasDeterministicSideEffectLoop verifies concrete, auditable repetition/resource-runaway
// invariants so ML anomaly scores ALONE can never deny tool execution.
func (s *SessionState) hasDeterministicSideEffectLoop(pending StepEvent) bool {
	n := len(s.Win16)
	if n < 4 {
		return false
	}
	sameExact := 0
	sameTarget := 0
	spawnCnt := 0
	for _, past := range s.Win16 {
		if past.ExactSig == pending.ExactSig {
			sameExact++
		}
		if past.TargetSig == pending.TargetSig {
			sameTarget++
		}
		if past.IsResourceSpawn {
			spawnCnt++
		}
	}
	// Invariant A: >= 4 identical side-effect calls in last 16 steps with >= 6 stagnant steps
	if sameExact >= 3 && s.StepsSinceProgress >= 6 {
		return true
	}
	// Invariant B: Resource/GUI spawning storm (>= 4 spawns with >= 6 stagnant steps)
	if (pending.IsResourceSpawn || pending.ToolCat == "gui_browser") && (spawnCnt >= 4 || s.ConsecSpawnNoProg >= 4) && s.StepsSinceProgress >= 5 {
		return true
	}
	// Invariant C: >= 4 consecutive identical explicit errors retrying same target
	if s.SameErrStreak >= 3 && sameTarget >= 3 {
		return true
	}
	return false
}

// shouldBlockAtL3 enforces Hazard #1: while InterventionLevel == 3, any ExactSig
// that already repeated >= 3 times (or was locked in L3BlockedSigs) remains
// blocked even if read-only probes (`ls`/`cat`/`pwd`) reset StepsSinceProgress
// or SameErrStreak, until a substantive edit or distinct non-read-only repair
// command runs!
func (s *SessionState) shouldBlockAtL3(pending StepEvent) bool {
	if s.L3BlockedSigs[pending.ExactSig] {
		return true
	}
	sameExact := 0
	for _, past := range s.Win16 {
		if past.ExactSig == pending.ExactSig {
			sameExact++
		}
	}
	if sameExact >= 3 {
		return true
	}
	return s.hasDeterministicSideEffectLoop(pending)
}

// HandlePostTool runs after a tool settles:
// 1) Updates the 12-D causal feature stream and deterministic counters.
// 2) Runs the frozen Stage 1 B5 Pareto scorer.
// 3) Applies Escape Verification (immediate reset to L0 on verified progress) or escalates L0 -> L1 -> L2 -> L3.
func HandlePostTool(mode Mode, bundle *ModelBundle, st *SessionState, callID, toolName string, args map[string]any, isError bool, errText string, outBytes int, canDeliverInline bool) PostToolOutcome {
	st.ensureMaps()
	var cachedNorm *StepEvent
	if callID != "" {
		if cached, ok := st.PendingCalls[callID]; ok {
			if toolName == "" {
				toolName = cached.ToolName
			}
			cachedNorm = cached.Normalized
			delete(st.PendingCalls, callID)
		}
	}

	var ev StepEvent
	if len(args) == 0 && cachedNorm != nil {
		ev = FinalizeStepEvent(*cachedNorm, isError, errText, outBytes)
	} else {
		ev = NormalizeToolCall(toolName, args, isError, errText, outBytes)
	}

	// Hazard #8: Exclude RecallDock's own read-only meta tools (`work_*`, `mem_*`, `doctor`, `guards`)
	// from RABM stagnation counting so self-inspection never inflates StepsSinceProgress!
	if ev.ToolCat == "recalldock" && !ev.IsProgress {
		if !ev.IsError && ev.ReadsContextDoc {
			st.ContextReady = true
		}
		return PostToolOutcome{Level: st.InterventionLevel}
	}

	priorExactCount := 0
	for _, past := range st.Win16 {
		if past.ExactSig == ev.ExactSig {
			priorExactCount++
		}
	}
	wasBlockedSig := st.L3BlockedSigs[ev.ExactSig]

	x := st.extractFeatures(ev)

	var sc StepScores
	if bundle != nil {
		sc = bundle.ScoreStep(st, x)
		st.LastB5 = sc.B5Hybrid
	}

	// Track unverified error state for Stop hook check
	if isError {
		st.UnverifiedToolError = true
	} else if ev.IsProgress || ev.IsReadOnlyDiag {
		// Subsequent clean diagnostic verification or substantive progress clears unverified error flag
		st.UnverifiedToolError = false
		st.StopContinueTurn = 0
	}

	// Update deterministic churn counters
	if ev.ToolCat == "meta_plan" {
		st.ConsecPlanChurn++
	} else if ev.IsProgress {
		st.ConsecPlanChurn = 0
	}
	if ev.IsResourceSpawn && !ev.IsProgress {
		st.ConsecSpawnNoProg++
	} else if ev.IsProgress {
		st.ConsecSpawnNoProg = 0
	}

	if mode == ModeOff || mode == ModeObserve {
		return PostToolOutcome{Level: st.InterventionLevel, Scores: sc}
	}

	clearEscalation := func() PostToolOutcome {
		st.InterventionLevel = 0
		st.ActiveReason = ""
		st.CooldownRemaining = 0
		st.HealthyRecovery = 0
		st.PendingGuidance = ""
		st.L3TrialUnlocked = false
		clear(st.L3BlockedSigs)
		return PostToolOutcome{Level: 0, Scores: sc}
	}

	// Escape verification: substantive non-error progress immediately clears active escalation!
	if !ev.IsError && (ev.ToolCat == "edit" || (ev.ToolCat == "recalldock" && ev.IsProgress) || (ev.IsProgress && st.StepsSinceProgress == 0)) {
		return clearEscalation()
	}

	// L3 Trial Unlock & Non-ReadOnly Repair Handling (Hazard #1 anti-deadlock):
	if st.InterventionLevel >= 3 && !ev.IsReadOnlyDiag && ev.ToolCat != "recalldock" {
		if st.L3TrialUnlocked {
			st.L3TrialUnlocked = false
			// A verification re-run after a concrete repair succeeded cleanly!
			if !ev.IsError && (wasBlockedSig || ev.IsProgress) {
				return clearEscalation()
			}
			if ev.IsError {
				st.L3BlockedSigs[ev.ExactSig] = true
			}
		} else if !ev.IsError && !wasBlockedSig && priorExactCount <= 1 && !ev.IsResourceSpawn {
			// A distinct non-read-only repair command (`chmod`/`mkdir`/`rm`/script fix) ran cleanly:
			// unlock ONE verification re-run of the previously blocked command!
			st.L3TrialUnlocked = true
		}
	}

	// Check deterministic early triggers alongside frozen ML B5 score
	detCycle := st.SameErrStreak >= 3 || st.ConsecPlanChurn >= 3 || (st.ConsecSpawnNoProg >= 3 && st.StepsSinceProgress >= 4) || (x[0] >= 0.40 && st.StepsSinceProgress >= 5)
	mlExceeded := bundle != nil && st.StepIdx >= MinStatisticalSteps && (sc.B5Hybrid > bundle.B5Hybrid.Theta005 || sc.B4cDeltaM > bundle.B4cDeltaMaha.Theta005)

	if !detCycle && !mlExceeded {
		// Pure read-only diagnostics (`ls`/`cat`/`pwd`) MUST NOT auto-decay L3 without a substantive fix!
		if st.InterventionLevel > 0 && (st.InterventionLevel < 3 || !ev.IsReadOnlyDiag) {
			st.HealthyRecovery++
			if st.HealthyRecovery >= 4 {
				return clearEscalation()
			}
		}
		return PostToolOutcome{Level: st.InterventionLevel, Scores: sc}
	}

	st.HealthyRecovery = 0
	reason := diagnoseFactor(x, st)

	if st.InterventionLevel == 0 {
		st.InterventionLevel = 1
		st.ActiveReason = reason
		st.CooldownRemaining = 3
		st.PromptedCounts[reason]++
		st.TotalNudges++
		msg := formatOnlineGuidance(1, reason, ev, st)
		if !canDeliverInline {
			st.PendingGuidance = msg
			return PostToolOutcome{Level: 1, Reason: reason, Scores: sc}
		}
		return PostToolOutcome{Message: msg, Level: 1, Reason: reason, Scores: sc}
	}

	if st.CooldownRemaining > 0 {
		st.CooldownRemaining--
		return PostToolOutcome{Level: st.InterventionLevel, Reason: st.ActiveReason, Scores: sc}
	}

	if st.InterventionLevel == 1 {
		st.InterventionLevel = 2
		st.ActiveReason = reason
		st.CooldownRemaining = 2
		st.PromptedCounts[reason]++
		st.TotalNudges++
		msg := formatOnlineGuidance(2, reason, ev, st)
		if !canDeliverInline {
			st.PendingGuidance = msg
			return PostToolOutcome{Level: 2, Reason: reason, Scores: sc}
		}
		return PostToolOutcome{Message: msg, Level: 2, Reason: reason, Scores: sc}
	}

	// Escalate to L3 ONLY in ModeAdaptive AND ONLY when deterministic side-effect loop holds!
	// If triggered solely by ML score without deterministic repetition, cap at L2.
	if mode == ModeAdaptive && st.hasDeterministicSideEffectLoop(ev) {
		st.InterventionLevel = 3
		st.ActiveReason = reason
		if !ev.IsReadOnlyDiag && ev.ToolCat != "recalldock" {
			st.L3BlockedSigs[ev.ExactSig] = true
		}
	}
	return PostToolOutcome{Level: st.InterventionLevel, Reason: st.ActiveReason, Scores: sc}
}

// HandleStop prevents premature "task completed" claims immediately after an
// unverified tool error, while enforcing strict dual loop-breakers so Stop hooks
// can NEVER form an infinite continuation loop.
func HandleStop(mode Mode, st *SessionState, terminationReason string, hostContinuationActive bool) StopOutcome {
	if mode == ModeOff || mode == ModeObserve {
		return StopOutcome{Continue: false}
	}
	// Dual loop-breaker 1: host reports this turn is already a hook-forced continuation or user canceled
	upperReason := strings.ToUpper(strings.TrimSpace(terminationReason))
	if hostContinuationActive || upperReason == "USER_CANCELED" || upperReason == "MAX_INVOCATIONS" || upperReason == "MAX_FORCED_INVOCATIONS" || upperReason == "MAX_TOKEN_BUDGET_EXCEEDED" {
		return StopOutcome{Continue: false}
	}
	// Dual loop-breaker 2: RecallDock's own per-turn (<=1) and per-session (<=2) hard caps
	if st.StopContinueTurn >= MaxStopContinuesPerTurn || st.StopContinueTotal >= MaxStopContinuesTotal {
		return StopOutcome{Continue: false}
	}
	if st.UnverifiedToolError {
		st.StopContinueTurn++
		st.StopContinueTotal++
		st.UnverifiedToolError = false // clear so even without state reset it won't re-fire for the same error
		st.TotalNudges++
		return StopOutcome{
			Continue: true,
			Message:  "[RecallDock Verification Check] The latest tool action reported an error without a subsequent state check. Verify actual state before claiming completion, or state the unresolved error plainly to the user.",
		}
	}
	return StopOutcome{Continue: false}
}

func (s *SessionState) extractFeatures(ev StepEvent) [FeatureDim]float64 {
	s.ensureMaps()
	if !ev.IsError && ev.ReadsContextDoc && ev.ToolCat != "recalldock" {
		// Distinguish RecallDock CLI invocation (`recalldock work/search/context`)
		// from static markdown files (`AGENTS.md`/`CLAUDE.md`)!
		if strings.HasPrefix(ev.ExactSig, "sh:recalldock:") {
			s.ContextReady = true
		} else {
			s.LocalDocsRead = true
		}
	} else if !ev.IsError && ev.ToolCat == "recalldock" {
		ht := strings.ToLower(ev.TargetHint)
		if strings.Contains(ht, "mem_") || strings.Contains(ht, "work_read") || strings.Contains(ht, "work_find") || strings.Contains(ht, "tools_call") {
			s.ContextReady = true
		}
	}

	genuineProg := false
	if !ev.IsError {
		switch {
		case ev.ToolCat == "edit" || (ev.ToolCat == "recalldock" && ev.IsProgress):
			genuineProg = true
		case ev.ToolCat == "read" && !s.SeenReadTargets[ev.TargetSig]:
			s.SeenReadTargets[ev.TargetSig] = true
			genuineProg = true
		case ev.IsProgress && !containsSig(s.Win16, ev.ExactSig):
			genuineProg = true
		}
	}

	if genuineProg {
		s.StepsSinceProgress = 0
	} else {
		inc := 1.0
		if ev.IsAsyncWait && !ev.IsResourceSpawn && s.StepsSinceProgress < 25.0 {
			inc = 0.25
		}
		s.StepsSinceProgress += inc
	}

	if (ev.ToolCat == "edit" || (ev.ToolCat == "recalldock" && ev.IsProgress)) && !ev.IsError {
		s.ReadonlyStreak = 0
	} else if ev.ToolCat == "read" || ev.ToolCat == "bash_poll" || ev.ToolCat == "web" {
		s.ReadonlyStreak++
	}

	if ev.IsError {
		if ev.ErrSig != "" && ev.ErrSig == s.LastErrSig {
			s.SameErrStreak++
		} else {
			s.SameErrStreak = 1
			s.LastErrSig = ev.ErrSig
		}
	} else {
		s.SameErrStreak = 0
		s.LastErrSig = ""
	}

	if len(s.Win16) == 16 {
		copy(s.Win16, s.Win16[1:])
		s.Win16[15] = ev
	} else {
		s.Win16 = append(s.Win16, ev)
	}
	if len(s.Out8) == 8 {
		copy(s.Out8, s.Out8[1:])
		s.Out8[7] = ev.OutBytes
	} else {
		s.Out8 = append(s.Out8, ev.OutBytes)
	}
	s.StepIdx++

	n := len(s.Win16)
	var exactRep, targRep float64
	if n > 1 {
		ec, tc := 0, 0
		for i := 0; i < n-1; i++ {
			if s.Win16[i].ExactSig == ev.ExactSig {
				ec++
			}
			if s.Win16[i].TargetSig == ev.TargetSig {
				tc++
			}
		}
		denom := float64(n - 1)
		exactRep = float64(ec) / denom
		targRep = float64(tc) / denom
	}

	bestCycle := 0.0
	for mode := 0; mode < 2; mode++ {
		weight := 1.0
		if mode == 1 {
			weight = 0.8
		}
		for p := 1; p <= 4; p++ {
			if n >= 2*p && n >= 6 {
				matches := 0
				totalCmp := n - p
				if totalCmp > 8 {
					totalCmp = 8
				}
				for k := 1; k <= totalCmp; k++ {
					var a, b string
					if mode == 0 {
						a, b = s.Win16[n-k].ExactSig, s.Win16[n-k-p].ExactSig
					} else {
						a, b = s.Win16[n-k].TargetSig, s.Win16[n-k-p].TargetSig
					}
					if a == b {
						matches++
					}
				}
				sc := weight * (float64(matches) / float64(totalCmp))
				if sc > bestCycle {
					bestCycle = sc
				}
			}
		}
	}

	entDrop := 0.0
	if n >= 4 {
		var counts [16]int
		var keys [16]string
		u := 0
		for i := 0; i < n; i++ {
			sig := s.Win16[i].ExactSig
			found := -1
			for j := 0; j < u; j++ {
				if keys[j] == sig {
					found = j
					break
				}
			}
			if found >= 0 {
				counts[found]++
			} else {
				keys[u] = sig
				counts[u] = 1
				u++
			}
		}
		ent := 0.0
		fn := float64(n)
		for j := 0; j < u; j++ {
			pr := float64(counts[j]) / fn
			ent -= pr * math.Log(pr)
		}
		if maxEnt := math.Log(fn); maxEnt > 0 {
			entDrop = 1.0 - ent/maxEnt
		}
	}

	progNorm := math.Log1p(s.StepsSinceProgress) / 5.0
	errRate := 0.0
	if n >= 3 {
		ec := 0
		for i := 0; i < n; i++ {
			if s.Win16[i].IsError {
				ec++
			}
		}
		errRate = float64(ec) / float64(n)
	}
	errStreak := math.Log1p(float64(s.SameErrStreak)) / 3.0

	resGrowth := 0.0
	if s.StepsSinceProgress >= 3.0 {
		rc := 0
		for i := 0; i < n; i++ {
			if s.Win16[i].IsResourceSpawn {
				rc++
			}
		}
		resGrowth = float64(rc) / float64(n)
	}
	roNorm := math.Log1p(float64(s.ReadonlyStreak)) / 5.0

	outStag := 0.0
	if len(s.Out8) >= 4 && targRep >= 0.4 && s.StepsSinceProgress >= 4.0 {
		mean := 0.0
		for _, v := range s.Out8 {
			mean += float64(v)
		}
		mean /= float64(len(s.Out8))
		variance := 0.0
		for _, v := range s.Out8 {
			d := float64(v) - mean
			variance += d * d
		}
		variance /= float64(len(s.Out8))
		denom := mean
		if denom < 10.0 {
			denom = 10.0
		}
		cv := math.Sqrt(variance) / denom
		if cv > 1.0 {
			cv = 1.0
		}
		outStag = 1.0 - cv
	}

	planChurn := 0.0
	if n >= 4 {
		pc := 0
		for i := 0; i < n; i++ {
			if s.Win16[i].ToolCat == "meta_plan" {
				pc++
			}
		}
		planChurn = float64(pc) / float64(n)
	}

	ctxGap := 0.0
	if !s.ContextReady && !s.LocalDocsRead && (ev.ToolCat == "edit" || ev.ToolCat == "gui_browser") {
		ctxGap = 1.0
	}

	return [FeatureDim]float64{
		exactRep, targRep, bestCycle, entDrop,
		progNorm, errRate, errStreak, resGrowth,
		roNorm, outStag, planChurn, ctxGap,
	}
}

func containsSig(win []StepEvent, sig string) bool {
	for i := range win {
		if win[i].ExactSig == sig {
			return true
		}
	}
	return false
}

func diagnoseFactor(x [FeatureDim]float64, st *SessionState) string {
	switch {
	case st.ConsecSpawnNoProg >= 3 || x[7] >= 0.25:
		return "stagnant_resource_growth"
	case st.SameErrStreak >= 3 || x[6] >= 0.45 || x[5] >= 0.40:
		return "repeated_error_cascade"
	case st.ConsecPlanChurn >= 3 || x[10] >= 0.35:
		return "excessive_plan_churn"
	case x[2] >= 0.65 || x[0] >= 0.40:
		return "structural_action_cycle"
	default:
		return "prolonged_no_progress"
	}
}

func formatOnlineGuidance(level int, reason string, ev StepEvent, st *SessionState) string {
	steps := int(math.Round(st.StepsSinceProgress))
	switch reason {
	case "stagnant_resource_growth":
		if level == 1 {
			return fmt.Sprintf("[RecallDock L1:stagnant_resource_growth] %d calls without verified progress while spawning/polling external resources (%s). Probe connection/runtime health and check persisted local/remote outputs before opening new tabs or retrying.", steps, ev.ToolName)
		}
		return fmt.Sprintf("[RecallDock L2:stagnant_resource_growth] Resource/GUI retries continue without state change (%d stagnant steps). Stop spawning new resources; run a read-only status check to verify if the remote runtime disconnected or results already exist, then recover or report the blocker.", steps)
	case "repeated_error_cascade":
		if level == 1 {
			return fmt.Sprintf("[RecallDock L1:repeated_error_cascade] %d consecutive errors on %s. Inspect the exact failure cause or missing precondition before retrying the same command.", st.SameErrStreak, ev.ToolName)
		}
		return fmt.Sprintf("[RecallDock L2:repeated_error_cascade] Repeated failures persist (%d errors, %d stagnant steps). Switch approach, inspect files read-only, or report the concrete blocker instead of retrying unchanged.", st.SameErrStreak, steps)
	case "excessive_plan_churn":
		return fmt.Sprintf("[RecallDock L%d:excessive_plan_churn] %d consecutive planning/meta transitions without executing target work. Execute the concrete diagnostic or edit directly.", level, st.ConsecPlanChurn)
	default:
		if level == 1 {
			return fmt.Sprintf("[RecallDock L1:%s] %d recent calls (%s) produced no verified state change. Check whether the target state already exists or requires a different tool/approach.", reason, steps, ev.ToolName)
		}
		return fmt.Sprintf("[RecallDock L2:%s] Stagnation persists (%d steps without verified progress). Perform a read-only state check to confirm ground truth, or record the blocker and conclude.", reason, steps)
	}
}
