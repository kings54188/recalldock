package workcapture

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Capture performs a read-only, zero-token deterministic snapshot capture for
// the target working directory and host session. It never mutates host logs,
// Git state, or RecallDock databases, making it safe for both CLI `--dry-run`
// and Phase 2 background goroutines.
func Capture(ctx context.Context, opts CaptureOptions) (SnapshotCard, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SnapshotCard{}, err
	}

	cwd := strings.TrimSpace(opts.CWD)
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return SnapshotCard{}, fmt.Errorf("resolve cwd: %w", err)
		}
	}
	if !filepath.IsAbs(cwd) {
		abs, err := filepath.Abs(cwd)
		if err != nil {
			return SnapshotCard{}, fmt.Errorf("resolve absolute cwd: %w", err)
		}
		cwd = abs
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return SnapshotCard{}, fmt.Errorf("cwd does not exist: %w", err)
	}
	if !info.IsDir() {
		return SnapshotCard{}, errors.New("cwd must be a directory")
	}
	canonicalCWD := canonicalPath(cwd)

	host := strings.ToLower(strings.TrimSpace(opts.Host))
	if host == "" {
		host = HostAuto
	}
	switch host {
	case HostAuto, HostAntigravity, HostDSH, HostClaudeCode, HostCodex:
	default:
		return SnapshotCard{}, fmt.Errorf("invalid host %q (allowed: auto, antigravity, dsh, claude-code, codex)", opts.Host)
	}
	opts.Host = host

	maxChars := opts.MaxChars
	if maxChars == 0 {
		maxChars = DefaultMaxChars
	}
	if maxChars < MinMaxChars || maxChars > MaxAllowedChars {
		return SnapshotCard{}, fmt.Errorf("max-chars must be between %d and %d", MinMaxChars, MaxAllowedChars)
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	card := SnapshotCard{
		Kind:          KindDeterministicSnapshot,
		Host:          HostNone,
		CWD:           canonicalCWD,
		Lane:          strings.TrimSpace(opts.Lane),
		CapturedAt:    nowFn().UTC().Format(time.RFC3339Nano),
		MaxChars:      maxChars,
		TriggerReason: strings.TrimSpace(opts.TriggerReason),
		AnomalyScore:  opts.AnomalyScore,
	}

	// 1. Host session discovery and streaming read-only log parsing.
	loc, locateErr := locateSession(ctx, opts, canonicalCWD)
	if loc != nil && loc.Host == HostDSH && loc.WorkspaceCWD != "" && !IsPluginInstallDir(loc.WorkspaceCWD) {
		card.CWD = loc.WorkspaceCWD
	}

	// 2. Read-only Git state collection (graceful downgrade on non-Git dirs).
	card.Git = collectGitSnapshot(ctx, card.CWD)
	var parsed *ParsedSession
	sessionErr := locateErr
	if loc != nil {
		card.Host = loc.Host
		card.SessionID = loc.SessionID
		card.SessionPath = loc.Path
		var parseErr error
		switch loc.Host {
		case HostAntigravity:
			parsed, parseErr = parseAntigravityTranscript(loc.Path, loc.SessionID, loc.Title)
		case HostDSH:
			parsed, parseErr = parseDSHSession(loc.Path, loc.SessionID)
		case HostClaudeCode:
			parsed, parseErr = parseClaudeSession(loc.Path, loc.SessionID)
		case HostCodex:
			parsed, parseErr = parseCodexSession(loc.Path, loc.SessionID)
		default:
			parseErr = fmt.Errorf("unsupported located host %q", loc.Host)
		}
		if parseErr != nil {
			sessionErr = fmt.Sprintf("failed to parse %s log: %v", loc.Host, parseErr)
			parsed = nil
		} else if parsed != nil {
			if parsed.SessionID != "" {
				card.SessionID = parsed.SessionID
			}
			if card.AnomalyScore == 0 {
				card.AnomalyScore = NewAnomalyScorer().Score(ExtractTrajectoryFeatures(parsed)).Score
			}
		}
	}

	// 3. Privacy redaction + deterministic bounded card rendering.
	san := newSanitizer(ctx, opts.PrivacyOpts)
	renderSnapshotCard(&card, parsed, sessionErr, san)
	return card, nil
}
