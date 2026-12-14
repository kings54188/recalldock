package workcapture

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"recalldock.local/recalldock/internal/store"
)

// locateSession finds the most recent matching host transcript for opts.CWD.
func locateSession(ctx context.Context, opts CaptureOptions, canonicalCWD string) (*LocatedSession, string) {
	if opts.SessionPath != "" {
		info, err := os.Stat(opts.SessionPath)
		if err != nil {
			return nil, fmt.Sprintf("explicit session path unreadable: %v", err)
		}
		host := opts.Host
		if host == "" || host == HostAuto {
			host = inferHostFromSessionPath(opts.SessionPath)
		}
		sid := opts.SessionID
		if sid == "" {
			sid = inferSessionIDFromPath(host, opts.SessionPath)
		}
		var wsCWD string
		if host == HostDSH {
			if hdr, err := peekDSHSessionHeader(opts.SessionPath); err == nil {
				wsCWD = resolveSessionWorkspaceCWD(hdr.CWD)
			}
		}
		return &LocatedSession{
			Host:         host,
			SessionID:    sid,
			Path:         opts.SessionPath,
			WorkspaceCWD: wsCWD,
			ModTime:      info.ModTime(),
			ExactMatch:   true,
		}, ""
	}

	host := normalizeLocateHost(opts.Host)

	switch host {
	case HostAntigravity:
		loc, reason := locateAntigravitySession(ctx, opts.AntigravityDir, canonicalCWD)
		return loc, reason
	case HostDSH:
		loc, reason := locateDSHSession(opts.DSHSessionsDir, canonicalCWD)
		return loc, reason
	case HostClaudeCode:
		loc, reason := locateClaudeSession(opts.ClaudeProjectsDir, canonicalCWD)
		return loc, reason
	case HostCodex:
		loc, reason := locateCodexSession(opts.CodexSessionsDir, canonicalCWD)
		return loc, reason
	case HostAuto:
		agLoc, agReason := locateAntigravitySession(ctx, opts.AntigravityDir, canonicalCWD)
		dshLoc, dshReason := locateDSHSession(opts.DSHSessionsDir, canonicalCWD)
		claudeLoc, claudeReason := locateClaudeSession(opts.ClaudeProjectsDir, canonicalCWD)
		codexLoc, codexReason := locateCodexSession(opts.CodexSessionsDir, canonicalCWD)
		if best := selectBestAutoLocated([]*LocatedSession{agLoc, dshLoc, claudeLoc, codexLoc}); best != nil {
			return best, ""
		}
		return nil, fmt.Sprintf("no matching session for cwd (antigravity: %s; dsh: %s; claude-code: %s; codex: %s)",
			agReason, dshReason, claudeReason, codexReason)
	default:
		return nil, fmt.Sprintf("unsupported host %q", host)
	}
}

func normalizeLocateHost(rawHost string) string {
	host := strings.ToLower(strings.TrimSpace(rawHost))
	if host == "" {
		return HostAuto
	}
	return host
}

func inferHostFromSessionPath(sessionPath string) string {
	lower := strings.ToLower(strings.ReplaceAll(sessionPath, "\\", "/"))
	switch {
	case strings.HasSuffix(lower, ".zstd"):
		return HostDSH
	case strings.Contains(lower, "/.claude/projects/"):
		return HostClaudeCode
	case strings.Contains(lower, "/.codex/sessions/") || strings.HasPrefix(strings.ToLower(filepath.Base(sessionPath)), "rollout-"):
		return HostCodex
	default:
		return HostAntigravity
	}
}

func selectBestAutoLocated(candidates []*LocatedSession) *LocatedSession {
	var best *LocatedSession
	for _, cand := range candidates {
		if cand == nil {
			continue
		}
		if best == nil || betterAutoLocated(cand, best) {
			best = cand
		}
	}
	return best
}

func betterAutoLocated(a, b *LocatedSession) bool {
	if a.ExactMatch != b.ExactMatch {
		return a.ExactMatch
	}
	return a.ModTime.After(b.ModTime)
}

func parseLocatedSession(loc *LocatedSession) (*ParsedSession, error) {
	if loc == nil {
		return nil, errors.New("nil located session")
	}
	switch loc.Host {
	case HostAntigravity:
		return parseAntigravityTranscript(loc.Path, loc.SessionID, loc.Title)
	case HostDSH:
		return parseDSHSession(loc.Path, loc.SessionID)
	case HostClaudeCode:
		return parseClaudeSession(loc.Path, loc.SessionID)
	case HostCodex:
		return parseCodexSession(loc.Path, loc.SessionID)
	default:
		return nil, fmt.Errorf("unsupported located host %q", loc.Host)
	}
}

func inferSessionIDFromPath(host, path string) string {
	clean := filepath.Clean(path)
	switch host {
	case HostAntigravity:
		// .../<cid>/.system_generated/logs/transcript.jsonl
		dir := filepath.Dir(filepath.Dir(filepath.Dir(clean)))
		base := filepath.Base(dir)
		if base != "" && base != "." && base != string(filepath.Separator) {
			return base
		}
	case HostClaudeCode:
		// .../<encoded-cwd>/<uuid>.jsonl
		base := strings.TrimSuffix(filepath.Base(clean), filepath.Ext(clean))
		if base != "" {
			return base
		}
	case HostCodex:
		// .../YYYY/MM/DD/rollout-<ts>-<session-id>.jsonl
		base := strings.TrimSuffix(filepath.Base(clean), filepath.Ext(clean))
		if base != "" {
			return base
		}
	}
	// DSH: .../<session-id>/session.v4.jsonl.zstd
	return filepath.Base(filepath.Dir(clean))
}

// comparePathMatch returns 3 for exact match, 2 if sessionRoot encloses cwd,
// 1 if cwd encloses sessionRoot, and 0 if unrelated.
func comparePathMatch(sessionRoot, cwd string) int {
	if sessionRoot == "" || cwd == "" {
		return 0
	}
	s := normalizeSlashPath(canonicalPath(sessionRoot))
	c := normalizeSlashPath(canonicalPath(cwd))
	if s == c {
		return 3
	}
	if strings.HasPrefix(c, s+"/") {
		return 2
	}
	if strings.HasPrefix(s, c+"/") {
		return 1
	}
	return 0
}

func normalizeSlashPath(p string) string {
	s := strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	s = strings.TrimRight(filepath.ToSlash(filepath.Clean(s)), "/")
	s = strings.ReplaceAll(s, "\\", "/")
	if runtime.GOOS == "windows" {
		s = strings.ToLower(s)
	}
	return s
}

func canonicalPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	cleaned := store.NormalizeWindowsShortPath(filepath.Clean(trimmed))
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return store.NormalizeWindowsShortPath(filepath.Clean(resolved))
	}
	return cleaned
}

func resolveSessionWorkspaceCWD(rawCWD string) string {
	trimmed := strings.TrimSpace(rawCWD)
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return ""
	}
	cleaned := canonicalPath(trimmed)
	if cleaned == "" || IsPluginInstallDir(cleaned) {
		return ""
	}
	info, err := os.Stat(cleaned)
	if err != nil || !info.IsDir() {
		return ""
	}
	return cleaned
}

// isGenericAncestorDir reports whether dir is a shared system/user root
// (filesystem root, temp directory, or user home) that should not be matched
// as an ancestor DSH session for a concrete subdirectory.
func isGenericAncestorDir(dir string) bool {
	n := normalizeSlashPath(canonicalPath(dir))
	if n == "" || n == "/" || (len(n) == 2 && n[1] == ':') {
		return true
	}
	for _, cand := range []string{"/tmp", "/var/tmp", os.TempDir()} {
		if cand != "" && n == normalizeSlashPath(canonicalPath(cand)) {
			return true
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if n == normalizeSlashPath(canonicalPath(home)) {
			return true
		}
	}
	return false
}
