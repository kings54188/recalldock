// Package verifier implements RecallDock's N2 on-demand deterministic Task
// Verifier. It strictly separates model completion claims and tool ACKs from
// verified target state:
//   - Ordinary Q&A or tasks without completion claims/contracts skip with zero work.
//   - Binds verification receipts to actual target file SHA-256 digests.
//   - Never mutates workspace files; if a check command mutates tracked targets,
//     verification fails closed.
//   - Indeterminate outcomes return StateUnknown, NEVER fabricating StateVerified.
package verifier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"recalldock.local/recalldock/internal/continuity"
)

type Status string

const (
	StatusSkippedNotApplicable Status = "SKIPPED_NOT_APPLICABLE"
	StatusVerified             Status = "VERIFIED"
	StatusFailed               Status = "FAILED"
	StatusUnknown              Status = "UNKNOWN"
)

// Contract defines an explicit, operator/workspace-authorized read-only
// verification specification (never populated from untrusted web/tool text).
type Contract struct {
	ID                     string            `json:"id"`
	RequiredFiles          []string          `json:"required_files,omitempty"`
	ForbiddenModifiedFiles map[string]string `json:"forbidden_modified_files,omitempty"` // relPath -> expected SHA-256
	AuthorizedCommand      []string          `json:"authorized_command,omitempty"`       // Executed directly without shell expansion
	CommandTimeout         time.Duration     `json:"command_timeout,omitempty"`
}

type Receipt struct {
	Status        Status            `json:"status"`
	ReasonCode    string            `json:"reason_code"`
	Message       string            `json:"message"`
	TargetDigests map[string]string `json:"target_digests,omitempty"`
	ReceiptDigest string            `json:"receipt_digest,omitempty"`
	VerifiedAtUTC string            `json:"verified_at_utc"`
}

// VerifyOnDemand evaluates completion readiness ONLY when an explicit completion
// claim is being checked on an enrolled task or when an explicit Contract is supplied.
// Ordinary unbound Q&A returns StatusSkippedNotApplicable immediately with zero I/O.
func VerifyOnDemand(ctx context.Context, cont interface {
	LoadState(string, string) (continuity.Snapshot, []continuity.Record, []continuity.DiagnosticWarning, error)
	RecordEvent(continuity.Scope, continuity.Record, bool) (continuity.Record, error)
}, scope continuity.Scope, completionClaimed bool, hasUnverifiedToolError bool, contract *Contract) (Receipt, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if !completionClaimed || !scope.ExplicitEnrolled || strings.TrimSpace(scope.Root) == "" {
		return Receipt{
			Status:        StatusSkippedNotApplicable,
			ReasonCode:    "VERIFIER_SKIPPED_NOT_APPLICABLE",
			Message:       "task is not enrolled or no completion claim was made",
			VerifiedAtUTC: now,
		}, nil
	}

	root := filepath.Clean(scope.Root)
	if hasUnverifiedToolError && contract == nil {
		return Receipt{
			Status:        StatusFailed,
			ReasonCode:    "UNVERIFIED_TOOL_ERROR_AT_COMPLETION",
			Message:       "completion claimed while latest tool execution reported an unverified non-zero/error outcome",
			VerifiedAtUTC: now,
		}, nil
	}

	var pendingAckOps []continuity.Record
	var unknownOps int
	if cont != nil && scope.Lane != "" {
		snap, tail, warnings, err := cont.LoadState(root, scope.Lane)
		if err != nil {
			return Receipt{}, err
		}
		if len(warnings) > 0 {
			return Receipt{}, errors.New("continuity journal has incomplete records")
		}
		{
			ops := make(map[string]continuity.Record, len(snap.Operations)+len(tail))
			for k, v := range snap.Operations {
				ops[k] = v
			}
			for _, r := range tail {
				if r.Kind != continuity.KindReadOnly && r.OpID != "" {
					ops[r.OpID] = r
				}
			}
			for _, op := range ops {
				switch op.State {
				case continuity.StatePrepared, continuity.StateDispatched, continuity.StateUnknown:
					unknownOps++
				case continuity.StateAcknowledged:
					if op.Kind == continuity.KindSideEffect {
						pendingAckOps = append(pendingAckOps, op)
					}
				}
			}
		}
	}

	if unknownOps > 0 {
		return Receipt{
			Status:        StatusUnknown,
			ReasonCode:    "UNCONFIRMED_IN_FLIGHT_SIDE_EFFECTS",
			Message:       fmt.Sprintf("%d side-effect operation(s) remain in PREPARED/DISPATCHED/UNKNOWN state", unknownOps),
			VerifiedAtUTC: now,
		}, nil
	}

	// Without an explicit verification contract, tool ACK alone NEVER proves task completion!
	if contract == nil {
		if len(pendingAckOps) > 0 {
			return Receipt{
				Status:        StatusUnknown,
				ReasonCode:    "ACK_WITHOUT_VERIFICATION_CONTRACT",
				Message:       "tool execution was acknowledged, but no deterministic verification contract exists to certify completion",
				VerifiedAtUTC: now,
			}, nil
		}
		return Receipt{
			Status:        StatusSkippedNotApplicable,
			ReasonCode:    "NO_CONTRACT_OR_PENDING_SIDE_EFFECTS",
			Message:       "no verification contract or pending side-effects",
			VerifiedAtUTC: now,
		}, nil
	}

	// 1. Check forbidden modified files (e.g., compliance-frozen files)
	digests := make(map[string]string, len(contract.RequiredFiles)+len(contract.ForbiddenModifiedFiles))
	for rel, wantSHA := range contract.ForbiddenModifiedFiles {
		abs, err := safeJoinUnderRoot(root, rel)
		if err != nil {
			return Receipt{Status: StatusFailed, ReasonCode: "INVALID_CONTRACT_PATH", Message: err.Error(), VerifiedAtUTC: now}, nil
		}
		gotSHA, err := continuity.FileSHA256(abs)
		if err != nil || gotSHA != wantSHA {
			return Receipt{
				Status:        StatusFailed,
				ReasonCode:    "FROZEN_FILE_HASH_MISMATCH",
				Message:       fmt.Sprintf("protected file %s digest changed (got %q want %q)", rel, gotSHA, wantSHA),
				VerifiedAtUTC: now,
			}, nil
		}
		digests[rel] = gotSHA
	}

	// 2. Check required artifact files exist & capture pre-command SHA-256 digests
	for _, rel := range contract.RequiredFiles {
		abs, err := safeJoinUnderRoot(root, rel)
		if err != nil {
			return Receipt{Status: StatusFailed, ReasonCode: "INVALID_CONTRACT_PATH", Message: err.Error(), VerifiedAtUTC: now}, nil
		}
		info, err := os.Lstat(abs)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return Receipt{
				Status:        StatusFailed,
				ReasonCode:    "REQUIRED_ARTIFACT_MISSING_OR_EMPTY",
				Message:       fmt.Sprintf("required deliverable %s is missing or empty", rel),
				VerifiedAtUTC: now,
			}, nil
		}
		sha, err := continuity.FileSHA256(abs)
		if err != nil || sha == "" {
			return Receipt{Status: StatusUnknown, ReasonCode: "ARTIFACT_READ_ERROR", Message: err.Error(), VerifiedAtUTC: now}, nil
		}
		digests[rel] = sha
	}

	// 3. Run optional authorized read-only verification command (no shell interpretation!)
	if len(contract.AuthorizedCommand) > 0 {
		timeout := contract.CommandTimeout
		if timeout <= 0 {
			timeout = 15 * time.Second
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(cctx, contract.AuthorizedCommand[0], contract.AuthorizedCommand[1:]...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return Receipt{
				Status:        StatusUnknown,
				ReasonCode:    "VERIFIER_COMMAND_TIMEOUT_UNKNOWN",
				Message:       "verification command timed out; outcome indeterminate",
				VerifiedAtUTC: now,
			}, nil
		}
		if err != nil {
			return Receipt{
				Status:        StatusFailed,
				ReasonCode:    "VERIFIER_COMMAND_FAILED",
				Message:       fmt.Sprintf("authorized check failed: %v (out_bytes=%d)", err, len(out)),
				TargetDigests: digests,
				VerifiedAtUTC: now,
			}, nil
		}

		// Ensure the verifier command itself did NOT mutate tracked deliverables!
		for rel, preSHA := range digests {
			abs, _ := safeJoinUnderRoot(root, rel)
			postSHA, _ := continuity.FileSHA256(abs)
			if postSHA != preSHA {
				return Receipt{
					Status:        StatusFailed,
					ReasonCode:    "VERIFIER_MUTATED_WORKSPACE",
					Message:       fmt.Sprintf("verifier command modified %s; read-only invariant violated", rel),
					VerifiedAtUTC: now,
				}, nil
			}
		}
	}

	recBody, _ := json.Marshal(map[string]any{
		"contract_id": contract.ID,
		"digests":     digests,
	})
	sum := sha256.Sum256(recBody)
	receiptHash := "sha256:" + hex.EncodeToString(sum[:])

	// Advance ACKNOWLEDGED side-effects to VERIFIED with cryptographic receipt ref
	if cont != nil && scope.Lane != "" {
		for _, op := range pendingAckOps {
			_, err := cont.RecordEvent(scope, continuity.Record{
				OpID:               op.OpID,
				AttemptID:          op.AttemptID,
				Kind:               continuity.KindVerify,
				OpType:             op.OpType,
				State:              continuity.StateVerified,
				TargetRef:          op.TargetRef,
				EvidenceRef:        receiptHash,
				SemanticGeneration: op.SemanticGeneration,
				ReasonCode:         "CONTRACT_VERIFIED",
			}, true)
			if err != nil {
				return Receipt{
					Status:        StatusUnknown,
					ReasonCode:    "VERIFICATION_PERSISTENCE_FAILED",
					Message:       "contract checks passed but verification evidence could not be persisted",
					TargetDigests: digests,
					VerifiedAtUTC: now,
				}, fmt.Errorf("persist verification event: %w", err)
			}
		}
	}

	return Receipt{
		Status:        StatusVerified,
		ReasonCode:    "CONTRACT_VERIFIED",
		Message:       "all deterministic contract checks and artifact digests verified",
		TargetDigests: digests,
		ReceiptDigest: receiptHash,
		VerifiedAtUTC: now,
	}, nil
}

func safeJoinUnderRoot(root, rel string) (string, error) {
	cleaned := filepath.Clean(rel)
	if filepath.IsAbs(cleaned) {
		r, err := filepath.Rel(root, cleaned)
		if err != nil || strings.HasPrefix(r, "..") {
			return "", errors.New("contract path escapes workspace root")
		}
		return cleaned, nil
	}
	joined := filepath.Join(root, cleaned)
	r, err := filepath.Rel(root, joined)
	if err != nil || strings.HasPrefix(r, "..") {
		return "", errors.New("contract path escapes workspace root")
	}
	return joined, nil
}
