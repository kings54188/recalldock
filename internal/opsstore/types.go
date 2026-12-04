package opsstore

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"recalldock.local/recalldock/internal/memorypolicy"
	"recalldock.local/recalldock/internal/worklog"
)

const SummaryLimit = 2048
const DetailLimit = 12288

var (
	ErrNotFound          = errors.New("task not found; use work_find (CLI: work find --root ABS_PATH) to select an exact root and lane")
	ErrIdentity          = errors.New("operations workspace identity differs; preserve data and reconcile explicitly")
	ErrGeneration        = worklog.ErrGeneration
	ErrOperationConflict = errors.New("operation ID already refers to different input")
	ErrBudget            = worklog.ErrBudget
	// ErrInvalidLane separates "your lane argument is malformed" from "that lane
	// does not exist". Both used to surface as ErrNotFound, so a caller that
	// mistyped a lane (capital letter, separator, traversal) was told to go find
	// a lane instead of fixing the argument.
	ErrInvalidLane = errors.New("invalid lane: use lowercase letters, digits, underscore or hyphen, starting with a letter or digit, at most 80 characters")
	// ErrNoEventAtGeneration separates "this generation exists but records no
	// event" from "this lane or generation does not exist". Reusing ErrNotFound
	// forced callers to probe generations blindly: with view=history, an event
	// lookup that missed looked exactly like a wrong lane.
	ErrNoEventAtGeneration = errors.New("no event at this generation; view=history marks which generations carry events")
	namePattern            = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,79}$`)
)

type Checkpoint struct {
	worklog.Checkpoint
	Status   string   `json:"status,omitempty"`
	Blockers []string `json:"blockers,omitempty"`
}

type Writer struct {
	Host             string `json:"host,omitempty"`
	HostSessionID    string `json:"host_session_id,omitempty"`
	GatewaySessionID string `json:"gateway_session_id,omitempty"`
}

type Task struct {
	Root       string `json:"root"`
	Lane       string `json:"lane"`
	ID         int64  `json:"checkpoint_id"`
	Generation int64  `json:"generation"`
	Kind       string `json:"kind,omitempty"`
	Goal       string `json:"goal"`
	Status     string `json:"status"`
	NeedsCheck bool   `json:"needs_check,omitempty"`
	// HasEvent marks generations that carry an event, so a caller reading a
	// history timeline can pick the right generation for view=event instead of
	// probing each one. Only populated by History.
	HasEvent  bool    `json:"has_event,omitempty"`
	UpdatedAt string  `json:"updated_at"`
	Replayed  bool    `json:"replayed,omitempty"`
	Writer    *Writer `json:"writer,omitempty"`
}

type FindOptions struct {
	Query  string
	After  string
	Order  string
	Status string
	Limit  int
}

type TaskPage struct {
	Tasks                  []Task                         `json:"tasks"`
	After                  string                         `json:"after,omitempty"`
	Before                 int64                          `json:"before,omitempty"`
	HasMore                bool                           `json:"has_more"`
	Total                  int                            `json:"total"`
	Order                  string                         `json:"order,omitempty"`
	DeterministicSnapshots []DeterministicSnapshotSummary `json:"deterministic_snapshots,omitempty"`
}

type GenerationConflictError struct {
	Expected int64
	Current  int64
}

func (e *GenerationConflictError) Error() string {
	return fmt.Sprintf("%s; expected=%d current=%d", ErrGeneration, e.Expected, e.Current)
}

func (e *GenerationConflictError) Unwrap() error { return ErrGeneration }

type Snapshot struct {
	Root                  string                 `json:"root"`
	Lane                  string                 `json:"lane"`
	ID                    int64                  `json:"checkpoint_id"`
	Generation            int64                  `json:"generation"`
	Kind                  string                 `json:"kind,omitempty"`
	UpdatedAt             string                 `json:"updated_at"`
	Checkpoint            Checkpoint             `json:"checkpoint"`
	Replayed              bool                   `json:"replayed,omitempty"`
	NeedsCheck            bool                   `json:"needs_check,omitempty"`
	Writer                *Writer                `json:"writer,omitempty"`
	DeterministicSnapshot *DeterministicSnapshot `json:"deterministic_snapshot,omitempty"`
}

type Event struct {
	ID               string `json:"id"`
	InputFingerprint string `json:"input_fingerprint"`
	Kind             string `json:"kind,omitempty"`
	Status           string `json:"status"`
	Summary          string `json:"summary"`
	Evidence         string `json:"evidence,omitempty"`
	Details          string `json:"details,omitempty"`
}

type Patch struct {
	Summary  *string   `json:"summary,omitempty"`
	Next     *[]string `json:"next,omitempty"`
	Status   *string   `json:"status,omitempty"`
	Blockers *[]string `json:"blockers,omitempty"`
}

type Envelope struct {
	Mode            string `json:"mode"`
	EstimatedTokens int    `json:"estimated_tokens"`
	Truncated       bool   `json:"truncated,omitempty"`
	Data            any    `json:"data"`
}

// DefaultBaseDir returns the platform-standard RecallDock user directory.
func DefaultBaseDir() (string, error) {
	if runtime.GOOS == "windows" {
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" && filepath.IsAbs(local) {
			return filepath.Join(filepath.Clean(local), "RecallDock"), nil
		}
		if cacheDir, err := os.UserCacheDir(); err == nil && filepath.IsAbs(cacheDir) {
			return filepath.Join(filepath.Clean(cacheDir), "RecallDock"), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(filepath.Clean(home), "AppData", "Local", "RecallDock"), nil
	}
	return filepath.Join(home, ".recalldock"), nil
}

func DataDir() (string, error) {
	if dir := os.Getenv("RECALLDOCK_DATA_DIR"); dir != "" {
		if !filepath.IsAbs(dir) {
			return "", errors.New("RECALLDOCK_DATA_DIR must be absolute")
		}
		return filepath.Clean(dir), nil
	}
	return DefaultBaseDir()
}

func safeText(s string, max int) bool {
	return len(s) <= max && utf8.ValidString(s) && !memorypolicy.ContainsSecret(s) && !memorypolicy.ContainsTranscript(s) && !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' })
}

func ValidateCheckpoint(root, lane string, cp Checkpoint) error {
	if !filepath.IsAbs(root) || len(root) > 1024 || !namePattern.MatchString(lane) {
		return errors.New("absolute root and exact safe lane required")
	}
	if err := worklog.ValidateCheckpoint(root, cp.Checkpoint); err != nil {
		return err
	}
	switch cp.Status {
	case "", "active", "blocked", "completed", "archived":
	default:
		return errors.New("invalid task status; allowed: active, blocked, completed, archived")
	}
	if len(cp.Blockers) > 5 {
		return ErrBudget
	}
	for _, b := range cp.Blockers {
		if !safeText(b, 240) {
			return errors.New("invalid blocker; use a short summary without secrets or transcripts")
		}
	}
	return validateDelivery(Snapshot{Root: root, Lane: lane, Checkpoint: cp})
}

func validateDelivery(snap Snapshot) error {
	snap.ID, snap.Generation = 9223372036854775807, 9223372036854775807
	snap.UpdatedAt = "2000-01-01T00:00:00.000000000Z"
	snap.Replayed, snap.NeedsCheck = true, true
	for _, mode := range []string{"l0", "l1", "l2"} {
		if _, err := EncodeSnapshot(snap, mode); err != nil {
			return err
		}
	}
	return nil
}

func validateEvent(e Event) error {
	if !namePattern.MatchString(e.ID) || e.InputFingerprint == "" || !safeText(e.InputFingerprint, 200) || strings.ContainsAny(e.InputFingerprint, "\r\n") || !safeText(e.Summary, 600) || !safeText(e.Evidence, 400) || !safeText(e.Details, 6000) {
		return errors.New("invalid bounded operation event")
	}
	switch e.Kind {
	case "", "progress", "attempt", "hypothesis", "blocker", "validation":
	default:
		return errors.New("invalid event kind")
	}
	switch e.Status {
	case "reported", "started", "applied", "failed", "needs_check":
	case "verified":
		if e.Evidence == "" {
			return errors.New("verified is a reported claim requiring an evidence reference")
		}
	default:
		return errors.New("invalid operation status; allowed: reported, started, applied, failed, needs_check, verified (verified requires evidence)")
	}
	return nil
}

func (s Snapshot) Task() Task {
	t := Task{Root: s.Root, Lane: s.Lane, ID: s.ID, Generation: s.Generation, Kind: s.Kind, Goal: clip(s.Checkpoint.Goal, 200), Status: s.Checkpoint.Status, NeedsCheck: s.NeedsCheck, UpdatedAt: s.UpdatedAt, Replayed: s.Replayed, Writer: s.Writer}
	for _, op := range s.Checkpoint.Operations {
		if op.Status == "started" || op.Status == "applied" || op.Status == "needs_check" {
			t.NeedsCheck = true
		}
	}
	return t
}

func EncodeSnapshot(s Snapshot, mode string) ([]byte, error) {
	var value any
	limit := SummaryLimit
	switch mode {
	case "l0":
		value = s.Task()
	case "l1":
		value = struct {
			Task
			Summary               string                     `json:"summary"`
			Next                  []string                   `json:"next,omitempty"`
			Blockers              []string                   `json:"blockers,omitempty"`
			DeterministicSnapshot *DeterministicSnapshotHint `json:"deterministic_snapshot,omitempty"`
		}{s.Task(), s.Checkpoint.Summary, s.Checkpoint.Next, s.Checkpoint.Blockers, s.DeterministicSnapshot.L1Hint()}
	case "l2":
		value = s
		limit = DetailLimit
	default:
		return nil, errors.New("mode must be l0, l1 or l2")
	}
	body, err := Encode(value, mode, limit)
	if errors.Is(err, ErrBudget) && mode == "l1" {
		// The first L1 payload did not fit the 2 KiB budget. The previous fallback
		// dropped next and blockers outright, which is a data-loss trap: "resume a
		// task, then write progress" is the main recovery flow, and a checkpoint
		// write replaces the whole record, so anything the L1 read silently omitted
		// disappeared from the task plan.
		//
		// Truncate in graded steps instead, and keep the task's forward-looking
		// fields whenever they can fit at all. Anything genuinely dropped is
		// counted in the response rather than vanishing.
		return encodeL1Fallback(s, limit)
	}
	if errors.Is(err, ErrBudget) && mode == "l2" && s.DeterministicSnapshot != nil {
		// Never let an attached safety-net snapshot break L2 encoding of a large formal checkpoint.
		trimmed := s
		dsCopy := *s.DeterministicSnapshot
		dsCopy.Card = clip(dsCopy.Card, 1200)
		dsCopy.Truncated = true
		trimmed.DeterministicSnapshot = &dsCopy
		if b, e2 := encode(trimmed, "l2", limit, true); e2 == nil {
			return b, nil
		}
		trimmed.DeterministicSnapshot = nil
		return encode(trimmed, "l2", limit, true)
	}
	return body, err
}

// encodeL1Fallback fits an L1 snapshot into the budget while keeping next and
// blockers if at all possible.
//
// The steps are ordered by what a resuming agent can least afford to lose:
// blockers (why work stopped) and next (what to do) before the free-text summary.
func encodeL1Fallback(s Snapshot, limit int) ([]byte, error) {
	summary := clip(s.Checkpoint.Summary, 500)
	next := clipLines(s.Checkpoint.Next, 120, 3)
	blockers := clipLines(s.Checkpoint.Blockers, 120, 5)

	type l1 struct {
		Task
		Summary         string   `json:"summary"`
		Next            []string `json:"next,omitempty"`
		Blockers        []string `json:"blockers,omitempty"`
		NextOmitted     int      `json:"next_omitted,omitempty"`
		BlockersOmitted int      `json:"blockers_omitted,omitempty"`
		DetailHint      string   `json:"detail_hint,omitempty"`
	}

	// Step 1: short summary, short next and blockers.
	candidate := l1{Task: s.Task(), Summary: clip(summary, 300), Next: next, Blockers: blockers}
	if body, err := encode(candidate, "l1", limit, true); err == nil {
		return body, nil
	}
	// Step 2: drop the summary to make room for the plan.
	candidate.Summary = clip(summary, 120)
	candidate.DetailHint = "summary shortened; read l2 with this generation for the full text"
	if body, err := encode(candidate, "l1", limit, true); err == nil {
		return body, nil
	}
	// Step 3: keep next, drop blockers but say how many and where to find them.
	candidate.Blockers = nil
	candidate.BlockersOmitted = len(s.Checkpoint.Blockers)
	candidate.DetailHint = "blockers present; read l2 with this generation for blockers and full details"
	if body, err := encode(candidate, "l1", limit, true); err == nil {
		return body, nil
	}
	// Step 4: keep one next step, since "what do I do next" is the minimum a
	// resuming agent needs.
	candidate.Next = firstLine(next)
	candidate.NextOmitted = len(next) - len(candidate.Next)
	if body, err := encode(candidate, "l1", limit, true); err == nil {
		return body, nil
	}
	// Step 5: last resort, L0 only. Still explicit about what was left out.
	candidate.Next = nil
	candidate.NextOmitted = len(s.Checkpoint.Next)
	candidate.DetailHint = "read l2 with this generation for summary, next steps, blockers and details"
	return encode(candidate, "l1", limit, true)
}

// clipLines truncates each line to maxBytes and keeps at most maxLines entries.
func clipLines(lines []string, maxBytes, maxLines int) []string {
	if len(lines) == 0 {
		return nil
	}
	if len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, clip(line, maxBytes))
	}
	return out
}

// firstLine returns at most one entry as a slice, or nil.
func firstLine(lines []string) []string {
	if len(lines) == 0 {
		return nil
	}
	return lines[:1]
}

func Encode(value any, mode string, limit int) ([]byte, error) {
	return encode(value, mode, limit, false)
}

func encode(value any, mode string, limit int, truncated bool) ([]byte, error) {
	e := Envelope{Mode: mode, Data: value, Truncated: truncated}
	body, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	e.EstimatedTokens = (len(body) + 16 + 2) / 3
	body, err = json.Marshal(e)
	if len(body)+1 > limit {
		return nil, ErrBudget
	}
	return append(body, '\n'), err
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func randomID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
func digest(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
