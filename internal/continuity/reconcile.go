package continuity

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"recalldock.local/recalldock/internal/opsstore"
)

// ResolveScopeEnrollment determines whether a task is enrolled in Continuity Guard
// without EVER creating a new Work lane or scanning repositories on ordinary Q&A.
func ResolveScopeEnrollment(ops *opsstore.Store, host, sessionID, root, explicitLane string, explicitOptIn bool) (Scope, bool) {
	return ResolveScopeEnrollmentContext(context.Background(), ops, host, sessionID, root, explicitLane, explicitOptIn)
}

func ResolveScopeEnrollmentContext(ctx context.Context, ops *opsstore.Store, host, sessionID, root, explicitLane string, explicitOptIn bool) (Scope, bool) {
	cleanRoot := CanonicalRoot(root)
	if cleanRoot == "" || !filepath.IsAbs(cleanRoot) {
		return Scope{}, false
	}
	lane := strings.TrimSpace(explicitLane)
	if lane != "" && explicitOptIn {
		return Scope{Host: host, SessionID: sessionID, Root: cleanRoot, Lane: lane, ExplicitEnrolled: true}, true
	}
	if ops == nil {
		return Scope{}, false
	}
	if lane != "" {
		snap, err := ops.ReadContext(ctx, cleanRoot, lane, 0)
		if err == nil && (snap.Checkpoint.Status == "active" || snap.Checkpoint.Status == "blocked") {
			return Scope{Host: host, SessionID: sessionID, Root: snap.Root, Lane: lane, ExplicitEnrolled: true}, true
		}
		return Scope{}, false
	}
	page, err := ops.Find(cleanRoot, opsstore.FindOptions{Limit: 1})
	if err == nil && len(page.Tasks) > 0 && (page.Tasks[0].Status == "active" || page.Tasks[0].Status == "blocked") {
		return Scope{Host: host, SessionID: sessionID, Root: page.Tasks[0].Root, Lane: page.Tasks[0].Lane, ExplicitEnrolled: true}, true
	}
	return Scope{}, false
}

// PrepareSideEffect records a durable PREPARED intent BEFORE a controlled
// side-effect executes, capturing the pre-execution SHA-256 of local targetFile
// (if applicable). If requireDurable is true and durable persistence fails, it
// returns ErrDurabilityRequired so the caller aborts BEFORE mutating state.
func PrepareSideEffect(b interface {
	RecordEvent(Scope, Record, bool) (Record, error)
}, scope Scope, opID, attemptID, opType, targetPath string, semanticGen int64, requireDurable bool) (Record, error) {
	var preHash string
	if strings.TrimSpace(targetPath) != "" && filepath.IsAbs(targetPath) {
		preHash, _ = FileSHA256(targetPath)
	}
	relRef := targetPath
	if filepath.IsAbs(targetPath) && strings.HasPrefix(filepath.Clean(targetPath), filepath.Clean(scope.Root)+string(filepath.Separator)) {
		if rel, err := filepath.Rel(scope.Root, targetPath); err == nil {
			relRef = rel
		}
	}
	return b.RecordEvent(scope, Record{
		OpID:               opID,
		AttemptID:          attemptID,
		Kind:               KindSideEffect,
		OpType:             opType,
		State:              StatePrepared,
		TargetRef:          relRef,
		TargetPreSHA256:    preHash,
		SemanticGeneration: semanticGen,
	}, requireDurable)
}

// Reconcile builds a bounded (<= 2 KiB) recovery brief by combining:
//  1. Latest semantic Work checkpoint (read-only; NEVER overwritten by automatic logs).
//  2. Continuity snapshot + incremental WAL tail.
//  3. Real local filesystem & Git status inspection (read-only; NEVER runs git reset/clean).
func Reconcile(ctx context.Context, b Backend, ops *opsstore.Store, root, lane string) (ResumeBrief, []byte, error) {
	cleanRoot := CanonicalRoot(root)
	cleanLane := strings.TrimSpace(lane)
	brief := ResumeBrief{
		SchemaVersion: SchemaVersion,
		Root:          cleanRoot,
		Lane:          cleanLane,
		ReasonCode:    "NO_CONTINUITY_RECORDS",
	}

	// 1. Read latest semantic Work checkpoint (strictly read-only; preserve ownership boundary)
	if ops != nil && cleanLane != "" {
		semSnap, err := ops.Read(cleanRoot, cleanLane, 0)
		if err == nil {
			brief.SemanticGeneration = semSnap.Generation
			brief.SemanticStatus = semSnap.Checkpoint.Status
			brief.SemanticGoal = clipUTF8(semSnap.Checkpoint.Goal, 180)
			brief.SemanticSummary = clipUTF8(semSnap.Checkpoint.Summary, 260)
			brief.SemanticNext = clipSlice(semSnap.Checkpoint.Next, 120, 3)
			brief.SemanticBlockers = clipSlice(semSnap.Checkpoint.Blockers, 120, 3)
		} else if errors.Is(err, opsstore.ErrNotFound) {
			brief.SemanticIntentMissing = true
		}
	} else {
		brief.SemanticIntentMissing = true
	}

	// 2. Load automatic continuity snapshot + incremental WAL tail
	snap, tail, warnings, err := b.LoadState(cleanRoot, cleanLane)
	if err != nil {
		brief.Warnings = warnings
		if errors.Is(err, ErrWALMiddleCorruption) {
			brief.ReasonCode = "CONTINUITY_WAL_CORRUPT"
		}
		return brief, nil, err
	}
	merged := snap
	if merged.Operations == nil {
		merged.Operations = make(map[string]Record)
	}
	maxSeq := snap.CoveredSeq
	for _, r := range tail {
		if r.Seq > maxSeq {
			maxSeq = r.Seq
		}
		applyRecordToSnapshot(&merged, r)
	}
	brief.CoveredSeq = snap.CoveredSeq
	brief.MaxSeq = maxSeq
	brief.CoalescedReadTotal = merged.CoalescedReadTotal

	if brief.SemanticIntentMissing && maxSeq > 0 {
		warnings = append(warnings, DiagnosticWarning{
			Code:    "SEMANTIC_INTENT_MISSING",
			Message: "no semantic Work checkpoint found; research goal is not inferred from tool history",
		})
	}

	// 3. Reconcile operations against REAL filesystem state (never trust PREPARED as unexecuted or ACKNOWLEDGED as verified)
	for _, opID := range merged.OpOrder {
		op, ok := merged.Operations[opID]
		if !ok {
			continue
		}
		recOp := ReconciledOp{
			OpID:           op.OpID,
			AttemptID:      op.AttemptID,
			OpType:         op.OpType,
			RecordedState:  op.State,
			EffectiveState: op.State,
			TargetRef:      op.TargetRef,
			EvidenceRef:    op.EvidenceRef,
		}
		switch op.State {
		case StatePrepared, StateDispatched:
			// Unconfirmed side-effect! Mark UNKNOWN and inspect real disk witness if available.
			recOp.EffectiveState = StateUnknown
			brief.UnconfirmedCount++
			recOp.Resolution = classifyUnknownTarget(cleanRoot, op)
		case StateAcknowledged:
			// Tool ACK != task VERIFIED! Never auto-promote ACKNOWLEDGED to completed/verified.
			if op.Kind == KindSideEffect {
				brief.PendingVerification++
			}
		}
		brief.Operations = append(brief.Operations, recOp)
	}

	if brief.UnconfirmedCount > 0 {
		warnings = append(warnings, DiagnosticWarning{
			Code:    "UNCONFIRMED_SIDE_EFFECT",
			Message: "interrupted with PREPARED/DISPATCHED side-effects; inspect resolution before any retry",
		})
	}
	brief.Warnings = warnings

	// 4. Inspect real Git working tree status read-only ( ONLY when enrolled records or semantic Work exist! )
	if maxSeq > 0 || !brief.SemanticIntentMissing {
		brief.DirtyGitPaths = readOnlyGitDirtyPaths(ctx, cleanRoot, 12)
	}

	switch {
	case brief.UnconfirmedCount > 0:
		brief.ReasonCode = "RECOVERED_WITH_UNKNOWN_SIDE_EFFECTS"
	case brief.PendingVerification > 0:
		brief.ReasonCode = "RECOVERED_PENDING_VERIFICATION"
	case maxSeq > 0:
		brief.ReasonCode = "RECOVERED_CLEAN_TAIL"
	case !brief.SemanticIntentMissing:
		brief.ReasonCode = "SEMANTIC_CHECKPOINT_ONLY"
	}

	encoded, err := encodeBoundedBrief(brief, ResumeBriefBudgetBytes)
	return brief, encoded, err
}

func classifyUnknownTarget(root string, op Record) UnknownResolution {
	ref := strings.TrimSpace(op.TargetRef)
	if ref == "" || strings.HasPrefix(ref, "[REDACTED_PATH:") || strings.Contains(ref, "://") {
		return ResolutionExternalUnverifiable
	}
	var abs string
	if filepath.IsAbs(ref) {
		abs = filepath.Clean(ref)
	} else {
		abs = filepath.Join(root, ref)
	}
	// Ensure path stays within root before probing
	rel, err := filepath.Rel(root, abs)
	if err != nil || strings.HasPrefix(rel, "..") {
		return ResolutionExternalUnverifiable
	}
	curHash, err := FileSHA256(abs)
	if err != nil {
		return ResolutionExternalUnverifiable
	}
	if curHash != op.TargetPreSHA256 {
		return ResolutionTargetModified
	}
	return ResolutionTargetUnchanged
}

// readOnlyGitDirtyPaths inspects `git status --porcelain=v1 -uall` without
// acquiring git index locks (`--no-optional-locks`) and NEVER modifies user files.
func readOnlyGitDirtyPaths(ctx context.Context, root string, maxItems int) []string {
	if _, err := os.Lstat(filepath.Join(root, ".git")); err != nil {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "git", "--no-optional-locks", "-C", root, "status", "--porcelain=v1", "-uall")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var paths []string
	for _, line := range strings.Split(string(out), "\n") {
		if len(line) < 4 {
			continue
		}
		entry := strings.TrimSpace(line)
		paths = append(paths, clipUTF8(entry, 100))
		if len(paths) >= maxItems {
			break
		}
	}
	return paths
}

func encodeBoundedBrief(brief ResumeBrief, budget int) ([]byte, error) {
	candidate := brief
	// Keep all unconfirmed UNKNOWN operations prioritized if trimming is needed
	for step := 0; step < 5; step++ {
		body, err := json.Marshal(candidate)
		if err != nil {
			return nil, err
		}
		if len(body) <= budget {
			return body, nil
		}
		switch step {
		case 0:
			candidate.SemanticSummary = clipUTF8(candidate.SemanticSummary, 100)
			if len(candidate.DirtyGitPaths) > 5 {
				candidate.DirtyGitPaths = candidate.DirtyGitPaths[:5]
			}
		case 1:
			// Filter Operations to keep UNKNOWN and ACKNOWLEDGED first
			var priority []ReconciledOp
			for _, op := range candidate.Operations {
				if op.EffectiveState == StateUnknown || op.EffectiveState == StateAcknowledged {
					priority = append(priority, op)
				}
			}
			if len(priority) > 8 {
				priority = priority[:8]
			}
			candidate.Operations = priority
		case 2:
			candidate.SemanticSummary = ""
			if len(candidate.Warnings) > 3 {
				candidate.Warnings = candidate.Warnings[:3]
			}
		case 3:
			candidate.DirtyGitPaths = nil
			if len(candidate.Operations) > 4 {
				candidate.Operations = candidate.Operations[:4]
			}
		}
	}
	return json.Marshal(candidate)
}

func clipUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes] + "…"
}

func clipSlice(items []string, maxEach, maxLen int) []string {
	if len(items) == 0 {
		return nil
	}
	if len(items) > maxLen {
		items = items[:maxLen]
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, clipUTF8(it, maxEach))
	}
	return out
}
