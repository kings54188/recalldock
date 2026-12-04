// Package workcapture implements zero-token, deterministic breakpoint snapshot
// extraction from local host transcripts (Antigravity, DSH, Claude Code, Codex)
// and read-only Git state, with privacy_guard redaction and strict
// character-budget rendering.
package workcapture

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"recalldock.local/recalldock/internal/privacy"
	"recalldock.local/recalldock/internal/store"
)

const (
	// KindDeterministicSnapshot marks safety-net snapshots stored in operations.db.
	KindDeterministicSnapshot = "deterministic_snapshot"

	// DefaultMaxChars is the default hard character (rune) budget for a rendered card.
	DefaultMaxChars = 3200
	// MinMaxChars is the floor below which a structured card cannot be meaningfully rendered.
	MinMaxChars = 400
	// MaxAllowedChars caps excessively large budgets so L2 delivery stays bounded.
	MaxAllowedChars = 10000

	HostAuto        = "auto"
	HostAntigravity = "antigravity"
	HostDSH         = "dsh"
	HostClaudeCode  = "claude-code"
	HostCodex       = "codex"
	HostNone        = "none"

	maxLineBytes          = 2 * 1024 * 1024  // 2 MiB single-line read cap (skips giant base64/image lines)
	antigravityTailBytes  = 4 * 1024 * 1024  // 4 MiB tail window for very large transcript.jsonl files
	antigravityHeadBytes  = 512 * 1024       // 512 KiB head scan cap to find first USER_INPUT
	claudeTailBytes       = 4 * 1024 * 1024  // 4 MiB tail window for large Claude Code JSONL files
	claudeHeadBytes       = 512 * 1024       // 512 KiB head scan cap to find session metadata & original goal
	codexTailBytes        = 4 * 1024 * 1024  // 4 MiB tail window for large Codex rollout JSONL files
	codexHeadBytes        = 512 * 1024       // 512 KiB head scan cap to find session_meta & original goal
	dshMaxDecompressBytes = 64 * 1024 * 1024 // 64 MiB streaming safety cap for .jsonl.zstd
)

// IsSupportedCaptureHost reports whether host has a built-in transcript parser
// for deterministic snapshots and sidecar auto-snapshot observation.
func IsSupportedCaptureHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case HostAntigravity, HostDSH, HostClaudeCode, HostCodex:
		return true
	default:
		return false
	}
}

// IsPluginInstallDir reports whether dir points to a host plugin installation
// directory (such as Antigravity's PLUGIN_ROOT or Claude's plugin cache) rather
// than a real user project workspace.
func IsPluginInstallDir(dir string) bool {
	norm := normalizePluginCheckPath(dir)
	if norm == "" {
		return false
	}
	for _, envKey := range []string{"PLUGIN_ROOT", "CLAUDE_PLUGIN_ROOT"} {
		if root := normalizePluginCheckPath(os.Getenv(envKey)); root != "" {
			if norm == root || strings.HasPrefix(norm, root+"/") {
				return true
			}
		}
	}
	padded := "/" + strings.TrimPrefix(norm, "/") + "/"
	for _, marker := range []string{
		"/.gemini/config/plugins/",
		"/.claude/plugins/",
	} {
		if strings.Contains(padded, marker) {
			return true
		}
	}
	return false
}

func normalizePluginCheckPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	if runtime.GOOS == "windows" {
		trimmed = store.NormalizeWindowsShortPath(trimmed)
	}
	// Replace backslashes before cleaning so Windows paths are matched uniformly on all platforms.
	s := strings.ReplaceAll(trimmed, "\\", "/")
	s = filepath.ToSlash(filepath.Clean(s))
	s = strings.ReplaceAll(s, "\\", "/")
	s = strings.TrimRight(s, "/")
	return strings.ToLower(s)
}

// CaptureOptions configures deterministic snapshot capture.
// It is designed for both CLI (`recalldock work capture`) and Phase 2 background
// goroutine triggers without requiring CLI flag parsing or interactive I/O.
type CaptureOptions struct {
	CWD                string              // Project working directory (defaults to os.Getwd()).
	Host               string              // "auto" (default), "antigravity", "dsh", "claude-code", or "codex".
	Lane               string              // Optional explicit lane hint for single-slot persistence.
	MaxChars           int                 // Rendered card rune budget (default DefaultMaxChars = 3200).
	SessionPath        string              // Optional explicit host log file override (bypasses discovery).
	SessionID          string              // Optional explicit session ID metadata override.
	AntigravityDir     string              // Optional override for ~/.gemini/antigravity-cli (for tests).
	DSHSessionsDir     string              // Optional override for ~/.dsh/sessions (for tests).
	ClaudeProjectsDir  string              // Optional override for ~/.claude/projects (for tests).
	CodexSessionsDir   string              // Optional override for ~/.codex/sessions (for tests).
	PrivacyOpts        privacy.ScanOptions // Optional additional privacy redaction rules.
	NoCreateRootMarker bool                // When true, never creates <cwd>/.recalldock/ops-root.json on save.
	TriggerReason      string              // Optional trigger provenance ("manual", "anomaly", "heartbeat", "exit_rescue").
	AnomalyScore       float64             // Optional precomputed anomaly score [0,1] attached by sidecar observer.
	Now                func() time.Time    // Optional clock injection for deterministic tests.
}

// GitSnapshot holds read-only Git working tree metadata.
type GitSnapshot struct {
	Available bool     `json:"available"`
	Reason    string   `json:"reason,omitempty"`
	Branch    string   `json:"branch,omitempty"`
	HeadShort string   `json:"head_short,omitempty"`
	Status    []string `json:"status,omitempty"`
	DiffStat  []string `json:"diff_stat,omitempty"`
}

// ChecklistItem represents one item from Antigravity update_steps or DSH todo/write.
type ChecklistItem struct {
	Title  string `json:"title"`
	Status string `json:"status"`
}

// FileChangeEvent records a recent file write/edit operation (path only, never sensitive body).
type FileChangeEvent struct {
	Tool string `json:"tool"`
	Path string `json:"path"`
}

// CommandEvent records a recent command execution and optional non-zero exit/error excerpt.
type CommandEvent struct {
	seq       int
	Command   string `json:"command"`
	Summary   string `json:"summary,omitempty"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
	ErrorText string `json:"error_text,omitempty"`
}

// InteractionTurn captures one core user request / assistant response exchange.
type InteractionTurn struct {
	User      string `json:"user,omitempty"`
	Assistant string `json:"assistant,omitempty"`
}

// SessionTelemetry captures lightweight quantitative trajectory statistics for
// PatchCore-style continuous anomaly scoring without retaining raw bodies.
type SessionTelemetry struct {
	TotalSteps          int            // Tool calls + user/assistant turns parsed in window.
	TotalUserTurns      int            // Number of real user messages observed.
	TotalCommands       int            // Number of shell commands observed.
	TotalCommandErrors  int            // Number of failed/non-zero shell commands.
	ConsecutiveFailures int            // Trailing streak of consecutive failed commands.
	TotalEdits          int            // Number of file write/edit calls observed.
	RecentEditCounts    map[string]int // Path -> edit count in recent sliding window.
	FailingCmdCounts    map[string]int // Normalized failing command prefix -> repeat count.
	RecentErrorEvents   int            // Total error events recorded in window.
}

// ParsedSession is the normalized, host-agnostic intermediate model extracted
// from Antigravity or DSH session logs before redaction and budget rendering.
type ParsedSession struct {
	Host             string
	SessionID        string
	SessionPath      string
	Title            string
	OriginalGoal     string
	Checklist        []ChecklistItem
	TaskActivities   []string
	RecentFileEdits  []FileChangeEvent
	RecentCommands   []CommandEvent
	RecentErrors     []string
	RecentTurns      []InteractionTurn
	SkippedSensitive int
	ParseWarnings    []string
	Telemetry        SessionTelemetry
}

// SnapshotCard is the deterministic, redacted, budget-bounded snapshot output.
type SnapshotCard struct {
	Kind             string            `json:"kind"`
	Host             string            `json:"host"`
	CWD              string            `json:"cwd"`
	Lane             string            `json:"lane,omitempty"`
	SessionID        string            `json:"session_id,omitempty"`
	SessionPath      string            `json:"session_path,omitempty"`
	CapturedAt       string            `json:"captured_at"`
	MaxChars         int               `json:"max_chars"`
	CharCount        int               `json:"char_count"`
	ByteCount        int               `json:"byte_count"`
	Truncated        bool              `json:"truncated"`
	RedactedCount    int               `json:"redacted_count"`
	SkippedSensitive int               `json:"skipped_sensitive"`
	AnomalyScore     float64           `json:"anomaly_score,omitempty"`
	TriggerReason    string            `json:"trigger_reason,omitempty"`
	SectionStatus    map[string]string `json:"section_status"`
	ParseWarnings    []string          `json:"parse_warnings,omitempty"`
	Goal             string            `json:"goal,omitempty"`
	Summary          string            `json:"summary,omitempty"`
	Next             []string          `json:"next,omitempty"`
	Blockers         []string          `json:"blockers,omitempty"`
	Git              *GitSnapshot      `json:"git,omitempty"`
	Rendered         string            `json:"rendered"`
}

// LocatedSession describes a discovered host transcript file.
type LocatedSession struct {
	Host         string
	SessionID    string
	Path         string
	Title        string
	WorkspaceCWD string
	ModTime      time.Time
	ExactMatch   bool
}
