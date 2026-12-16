// Package continuity implements RecallDock's experimental P0 Continuity Guard
// (A1 prototype). It captures minimal, privacy-screened execution recovery
// evidence for enrolled tasks so interrupted sessions (e.g. sudden quota
// exhaustion or SIGKILL without Stop/SessionEnd) can resume safely from real
// filesystem/Git ground truth without overwriting semantic Work checkpoints.
package continuity

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"recalldock.local/recalldock/internal/memorypolicy"
)

const (
	SchemaVersion          = 1
	PolicyVersion          = "continuity-v1"
	ResumeBriefBudgetBytes = 2048
	MaxTargetRefBytes      = 240
	MaxEvidenceRefBytes    = 240
	MaxActiveOpsInSnapshot = 64
)

type OpState string

const (
	StatePrepared     OpState = "PREPARED"
	StateDispatched   OpState = "DISPATCHED"
	StateAcknowledged OpState = "ACKNOWLEDGED"
	StateVerified     OpState = "VERIFIED"
	StateFailed       OpState = "FAILED"
	StateUnknown      OpState = "UNKNOWN"
)

type OpKind string

const (
	KindSideEffect  OpKind = "side_effect"
	KindReadOnly    OpKind = "read_only"
	KindVerify      OpKind = "verification"
	KindQuotaNotice OpKind = "quota_or_compact_notice"
)

type UnknownResolution string

const (
	ResolutionNone                 UnknownResolution = ""
	ResolutionTargetModified       UnknownResolution = "UNKNOWN_TARGET_MODIFIED"
	ResolutionTargetUnchanged      UnknownResolution = "UNKNOWN_TARGET_UNCHANGED"
	ResolutionExternalUnverifiable UnknownResolution = "UNKNOWN_EXTERNAL_UNVERIFIABLE"
)

var (
	ErrNotEnrolled        = errors.New("task is not enrolled in continuity protection; ordinary chat records nothing")
	ErrDurabilityRequired = errors.New("durable pre-side-effect intent write failed; side-effect refused before execution")
	ErrSymlinkRejected    = errors.New("continuity directory or file must not be a symlink")
	ErrPrivacyBlocked     = errors.New("target reference blocked by continuity privacy policy")
	ErrSchemaUnsupported  = errors.New("unsupported continuity schema version")
	ErrLockInodeMismatch  = errors.New("continuity lock file inode changed during acquisition")
)

type Scope struct {
	Host             string `json:"host,omitempty"`
	SessionID        string `json:"session_id,omitempty"` // Empty when unknown; never fabricated
	Root             string `json:"root"`
	Lane             string `json:"lane"`
	ExplicitEnrolled bool   `json:"-"`
}

type Record struct {
	Seq                uint64  `json:"seq"`
	SchemaVersion      int     `json:"schema_version"`
	PolicyVersion      string  `json:"policy_version"`
	Host               string  `json:"host,omitempty"`
	SessionID          string  `json:"session_id,omitempty"`
	Root               string  `json:"root"`
	Lane               string  `json:"lane"`
	OpID               string  `json:"op_id"`
	AttemptID          string  `json:"attempt_id"`
	Kind               OpKind  `json:"kind"`
	OpType             string  `json:"op_type"`
	State              OpState `json:"state"`
	TargetRef          string  `json:"target_ref,omitempty"`
	TargetPreSHA256    string  `json:"target_pre_sha256,omitempty"`
	TargetPostSHA256   string  `json:"target_post_sha256,omitempty"`
	EvidenceRef        string  `json:"evidence_ref,omitempty"`
	SemanticGeneration int64   `json:"semantic_generation"`
	CoalescedReads     int     `json:"coalesced_reads,omitempty"`
	TimestampUnixNano  int64   `json:"ts_nano"`
	ReasonCode         string  `json:"reason_code,omitempty"`
}

type Snapshot struct {
	SchemaVersion          int               `json:"schema_version"`
	PolicyVersion          string            `json:"policy_version"`
	CoveredSeq             uint64            `json:"covered_seq"`
	Root                   string            `json:"root"`
	Lane                   string            `json:"lane"`
	LastSemanticGeneration int64             `json:"last_semantic_generation"`
	CoalescedReadTotal     int               `json:"coalesced_read_total"`
	Operations             map[string]Record `json:"operations"`
	OpOrder                []string          `json:"op_order"`
	UpdatedAtUnixNano      int64             `json:"updated_at_nano"`
}

type DiagnosticWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type ReconciledOp struct {
	OpID           string            `json:"op_id"`
	AttemptID      string            `json:"attempt_id"`
	OpType         string            `json:"op_type"`
	RecordedState  OpState           `json:"recorded_state"`
	EffectiveState OpState           `json:"effective_state"`
	Resolution     UnknownResolution `json:"resolution,omitempty"`
	TargetRef      string            `json:"target_ref,omitempty"`
	EvidenceRef    string            `json:"evidence_ref,omitempty"`
}

type ResumeBrief struct {
	SchemaVersion         int                 `json:"schema_version"`
	Root                  string              `json:"root"`
	Lane                  string              `json:"lane"`
	SemanticGeneration    int64               `json:"semantic_generation"`
	SemanticStatus        string              `json:"semantic_status,omitempty"`
	SemanticIntentMissing bool                `json:"semantic_intent_missing,omitempty"`
	SemanticGoal          string              `json:"semantic_goal,omitempty"`
	SemanticSummary       string              `json:"semantic_summary,omitempty"`
	SemanticNext          []string            `json:"semantic_next,omitempty"`
	SemanticBlockers      []string            `json:"semantic_blockers,omitempty"`
	CoveredSeq            uint64              `json:"covered_seq"`
	MaxSeq                uint64              `json:"max_seq"`
	CoalescedReadTotal    int                 `json:"coalesced_read_total,omitempty"`
	UnconfirmedCount      int                 `json:"unconfirmed_count"`
	PendingVerification   int                 `json:"pending_verification"`
	Operations            []ReconciledOp      `json:"operations,omitempty"`
	DirtyGitPaths         []string            `json:"dirty_git_paths,omitempty"`
	Warnings              []DiagnosticWarning `json:"warnings,omitempty"`
	ReasonCode            string              `json:"reason_code"`
}

// Backend abstracts Prototype A (SQLite WAL) and Prototype B (Framed WAL + Snapshot)
// so both undergo identical crash, concurrency, fault-injection, and latency tests.
type Backend interface {
	RecordEvent(scope Scope, rec Record, requireDurable bool) (Record, error)
	Compact(scope Scope) (Snapshot, error)
	LoadState(root, lane string) (Snapshot, []Record, []DiagnosticWarning, error)
	Close() error
}

var defaultSensitivePathMarkers = []string{
	"private-fixtures",
	"/.ssh/",
	"/.gnupg/",
	"/.aws/",
	".env",
	"id_rsa",
	"id_ed25519",
}

// ScreenTargetRef enforces privacy policy on resource references before any
// continuity record reaches disk: secrets and raw transcripts are rejected, and
// sensitive/excluded paths are redacted to an irreversible keyed/salted token.
func ScreenTargetRef(rawTarget string, extraExcluded []string) (string, error) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		return "", nil
	}
	if !utf8.ValidString(trimmed) || strings.ContainsFunc(trimmed, func(r rune) bool {
		return unicode.IsControl(r)
	}) {
		return "", ErrPrivacyBlocked
	}
	if memorypolicy.ContainsSecret(trimmed) || memorypolicy.ContainsTranscript(trimmed) {
		return "", ErrPrivacyBlocked
	}
	slashed := filepath.ToSlash(trimmed)
	lower := strings.ToLower(slashed)
	for _, m := range defaultSensitivePathMarkers {
		if strings.Contains(lower, strings.ToLower(m)) || strings.HasSuffix(lower, strings.ToLower(m)) {
			sum := sha256.Sum256([]byte("continuity-redact:" + slashed))
			return "[REDACTED_PATH:" + hex.EncodeToString(sum[:6]) + "]", nil
		}
	}
	for _, m := range extraExcluded {
		if m != "" && strings.Contains(lower, strings.ToLower(filepath.ToSlash(m))) {
			sum := sha256.Sum256([]byte("continuity-redact:" + slashed))
			return "[REDACTED_PATH:" + hex.EncodeToString(sum[:6]) + "]", nil
		}
	}
	if len(trimmed) > MaxTargetRefBytes {
		sum := sha256.Sum256([]byte(trimmed))
		trimmed = trimmed[:MaxTargetRefBytes-18] + "#" + hex.EncodeToString(sum[:6])
	}
	return trimmed, nil
}

// FileSHA256 computes the SHA-256 hex digest of a regular local file, returning
// ("", nil) when the file does not exist so recovery can distinguish untouched
// vs created/modified targets without modifying anything.
func FileSHA256(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// CanonicalRoot normalizes a workspace/worktree path by resolving symlinks (or
// the deepest existing ancestor if the leaf does not exist yet), cleaning
// separators, and upper-casing Windows drive letters, while keeping each git
// linked worktree as its own distinct canonical root.
func CanonicalRoot(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	resolved := cleaned
	if eval, err := filepath.EvalSymlinks(cleaned); err == nil {
		resolved = filepath.Clean(eval)
	} else {
		cur := cleaned
		var tail []string
		for i := 0; i < 16; i++ {
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			tail = append([]string{filepath.Base(cur)}, tail...)
			if evalParent, perr := filepath.EvalSymlinks(parent); perr == nil {
				elems := append([]string{evalParent}, tail...)
				resolved = filepath.Clean(filepath.Join(elems...))
				break
			}
			cur = parent
		}
	}
	if runtime.GOOS == "windows" && len(resolved) >= 2 && resolved[1] == ':' && resolved[0] >= 'a' && resolved[0] <= 'z' {
		resolved = strings.ToUpper(resolved[:1]) + resolved[1:]
	}
	return resolved
}

func streamKey(root, lane string) string {
	sum := sha256.Sum256([]byte(CanonicalRoot(root) + "\x00" + strings.TrimSpace(lane)))
	return hex.EncodeToString(sum[:16])
}
