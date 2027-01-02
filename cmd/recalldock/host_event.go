package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"recalldock.local/recalldock/internal/memorypolicy"
	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/project"
	"recalldock.local/recalldock/internal/store"
)

const hostEventBusyTimeout = 60 * time.Millisecond
const hostEventDeadline = 250 * time.Millisecond

// Only native lifecycle registration uses this deadline. Explicit project
// provisioning and the retired DSH streaming bridge keep their CLI semantics.
func runHostEventCommand(cfg store.Config, args []string, in io.Reader, out, stderr io.Writer) error {
	if len(args) == 0 || slices.Contains(args[1:], "--auto-project") || (args[0] != "codex" && args[0] != "claude-code" && args[0] != "antigravity") {
		return runHostEvent(cfg, args, in, out)
	}
	var once sync.Once
	report := func() { once.Do(func() { fmt.Fprintln(stderr, "RecallDock lifecycle: session registration skipped") }) }
	timer := time.AfterFunc(hostEventDeadline, func() { report(); os.Exit(0) })
	defer timer.Stop()
	if err := runHostEvent(cfg, args, in, out); err != nil {
		report()
	}
	return nil
}

// Host events consume only lifecycle metadata. Prompt and transcript fields,
// if supplied by a host, are deliberately neither stored nor returned.
func runHostEvent(cfg store.Config, args []string, in io.Reader, out io.Writer) error {
	if handled, nextIn, err := maybeAcknowledgeLegacyGuardHook(args, in, out); handled {
		return err
	} else if nextIn != nil {
		in = nextIn
	}
	if len(args) == 0 || (args[0] != "codex" && args[0] != "claude-code" && args[0] != "antigravity") {
		return errors.New("unsupported host")
	}
	options, err := parseCLIOptions(args[1:], []string{"--event"}, []string{"--auto-project"})
	if err != nil {
		return err
	}
	autoProject := options.Flags["--auto-project"]
	if args[0] == "antigravity" {
		if options.Values["--event"] != "SessionStart" {
			return errors.New("Antigravity requires the trusted hook command to specify --event SessionStart")
		}
	} else if _, present := options.Values["--event"]; present {
		return errors.New("--event is only supported for Antigravity SessionStart")
	}
	b, err := io.ReadAll(io.LimitReader(in, 16385))
	if err != nil || len(b) > 16384 {
		return errors.New("invalid or oversized event")
	}
	var event struct {
		ID   string `json:"session_id"`
		CWD  string `json:"cwd"`
		Name string `json:"hook_event_name"`
	}
	if args[0] == "antigravity" {
		var native struct {
			ConversationID string   `json:"conversationId"`
			WorkspacePaths []string `json:"workspacePaths"`
		}
		if json.Unmarshal(b, &native) != nil {
			return errors.New("invalid lifecycle event")
		}
		if len(native.WorkspacePaths) != 1 {
			return errors.New("Antigravity lifecycle requires exactly one workspace path; multi-workspace conversations remain unbound")
		}
		event.ID = native.ConversationID
		event.Name = options.Values["--event"]
		event.CWD = native.WorkspacePaths[0]
	} else if json.Unmarshal(b, &event) != nil {
		return errors.New("invalid lifecycle event")
	}
	subagentStart := args[0] == "codex" && event.Name == "SubagentStart"
	if event.Name != "SessionStart" && event.Name != "SessionEnd" && !subagentStart {
		return errors.New("invalid lifecycle event")
	}
	if subagentStart {
		var native struct {
			AgentID string `json:"agent_id"`
		}
		if json.Unmarshal(b, &native) != nil || event.ID == "" || memorypolicy.ValidateSessionID("codex-"+event.ID) != nil {
			return errors.New("invalid subagent lifecycle metadata")
		}
		if autoProject {
			return errors.New("subagents must reuse an existing project binding")
		}
		event.ID = native.AgentID
	}
	id := args[0] + "-" + event.ID
	if event.ID == "" || memorypolicy.ValidateSessionID(id) != nil || !filepath.IsAbs(event.CWD) || memorypolicy.ValidateLifecycleMetadata(map[string]any{"id": id, "directory": event.CWD}, false) != nil {
		return errors.New("invalid lifecycle metadata")
	}
	// Avoid creating a new database for unconfigured projects on startup.
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "recalldock.db")); err != nil && !(autoProject && event.Name == "SessionStart") {
		return nil
	}
	if !autoProject {
		cfg.SQLiteBusyTimeout = hostEventBusyTimeout
	}
	s, err := store.New(cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	d := project.DetectExplicitWithRegistry(event.CWD, s)
	if autoProject && event.Name == "SessionStart" {
		d, err = ensureHostProject(s, cfg.DataDir, event.CWD)
		if err != nil {
			return err
		}
	}
	if d.Error != nil {
		return errors.New("project binding is invalid")
	}
	if (d.Source != project.SourceRegistered && d.Source != project.SourceConfig && d.Source != project.SourceWorktreeMain) || d.Project == "" {
		return nil
	}
	dir := strings.TrimSpace(d.Path)
	if dir == "" {
		return errors.New("project root unavailable")
	}
	if memorypolicy.ValidateLifecycleMetadata(map[string]any{"id": id, "directory": dir, "project": d.Project}, false) != nil {
		return errors.New("invalid project metadata")
	}
	existing, getErr := s.GetSession(id)
	if getErr != nil && !errors.Is(getErr, sql.ErrNoRows) {
		return errors.New("session lookup failed")
	}
	if getErr == nil && (existing.Project != d.Project || !sameHostPath(existing.Directory, dir)) {
		return errors.New("session belongs to a different project root")
	}
	if getErr == nil && store.NormalizeSessionOrigin(existing.Origin) != store.SessionOriginHost {
		return errors.New("existing session was not registered by the trusted host lifecycle")
	}
	if event.Name == "SessionEnd" {
		if getErr != nil {
			return nil
		}
		firstEnd := existing.EndedAt == nil
		if err := s.EndSession(id, ""); err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(cfg.DataDir, "operations.db")); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		ops, err := openHostOperations(cfg, autoProject)
		if err != nil {
			return err
		}
		defer ops.Close()
		var verified []opsstore.VerifiedOperation
		var vErr error
		if firstEnd {
			verified, vErr = ops.SessionVerifiedOperationsIncludingEnded(id, args[0], dir)
		}
		if err := ops.EndHostSession(id, args[0], dir); err != nil {
			return err
		}
		if vErr != nil {
			return vErr
		}
		if candidates := buildVerifiedOutcomeCandidates(verified); len(candidates) > 0 {
			if _, err := s.CommitMemoryCandidates(store.CommitMemoryCandidatesParams{
				SessionID:  id,
				Project:    d.Project,
				Candidates: candidates,
			}); err != nil {
				return err
			}
		}
		return nil
	}
	if getErr != nil {
		if err := s.CreateSessionWithOrigin(id, d.Project, dir, store.SessionOriginHost); err != nil {
			return err
		}
	} else if existing.EndedAt != nil {
		if err := s.ResumeSession(id, d.Project, existing.Directory); err != nil {
			return err
		}
	}
	ops, err := openHostOperations(cfg, autoProject)
	if err != nil {
		return err
	}
	defer ops.Close()
	if err := ops.RegisterHostSession(id, args[0], dir); err != nil {
		return err
	}
	return nil
}

func openHostOperations(cfg store.Config, autoProject bool) (*opsstore.Store, error) {
	if autoProject {
		return opsstore.Open(cfg.DataDir, true)
	}
	return opsstore.OpenWithBusyTimeout(cfg.DataDir, true, hostEventBusyTimeout)
}

func sameHostPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func buildVerifiedOutcomeCandidates(verified []opsstore.VerifiedOperation) []store.MemoryCandidateInput {
	if len(verified) == 0 {
		return nil
	}
	ordered := append([]opsstore.VerifiedOperation(nil), verified...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].CreatedAt != ordered[j].CreatedAt {
			return ordered[i].CreatedAt < ordered[j].CreatedAt
		}
		if ordered[i].Lane != ordered[j].Lane {
			return ordered[i].Lane < ordered[j].Lane
		}
		return ordered[i].OpID < ordered[j].OpID
	})
	if len(ordered) > store.MaxCandidatesPerCommit {
		ordered = ordered[len(ordered)-store.MaxCandidatesPerCommit:]
	}
	out := make([]store.MemoryCandidateInput, 0, len(ordered))
	for _, v := range ordered {
		goal := collapseSingleLine(v.Goal)
		detail := collapseSingleLine(v.Summary)
		if detail == "" {
			detail = collapseSingleLine(v.InputFingerprint)
		}
		evidence := collapseSingleLine(v.Evidence)
		var statement string
		if detail == "" || detail == goal {
			statement = fmt.Sprintf("Verified outcome [%s/%s] (%s); evidence: %s", v.Lane, v.OpID, goal, evidence)
		} else {
			statement = fmt.Sprintf("Verified outcome [%s/%s] (%s): %s; evidence: %s", v.Lane, v.OpID, goal, detail, evidence)
		}
		statement = clipUTF8Bytes(statement, 1800)
		ref := clipUTF8Bytes(fmt.Sprintf("work-checkpoint:%s@g%d/%s %s", v.Lane, v.Generation, v.OpID, evidence), 480)
		evRef := store.CandidateEvidenceRef{
			Kind: store.EvidenceKindSource,
			Ref:  ref,
		}
		if ts, err := time.Parse(time.RFC3339Nano, v.CreatedAt); err == nil {
			evRef.ObservedAt = ts.UTC().Format(time.RFC3339)
		}
		out = append(out, store.MemoryCandidateInput{
			Category:     store.CandidateCategoryVerifiedOutcome,
			Statement:    statement,
			Confidence:   0.9,
			EvidenceRefs: []store.CandidateEvidenceRef{evRef},
		})
	}
	return out
}

func collapseSingleLine(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\r", "")), " ")
}

func clipUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
