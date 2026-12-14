package workcapture

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"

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
			lower := strings.ToLower(strings.ReplaceAll(opts.SessionPath, "\\", "/"))
			switch {
			case strings.HasSuffix(lower, ".zstd"):
				host = HostDSH
			case strings.Contains(lower, "/.claude/projects/"):
				host = HostClaudeCode
			case strings.Contains(lower, "/.codex/sessions/") || strings.HasPrefix(strings.ToLower(filepath.Base(opts.SessionPath)), "rollout-"):
				host = HostCodex
			default:
				host = HostAntigravity
			}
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

	host := strings.ToLower(strings.TrimSpace(opts.Host))
	if host == "" {
		host = HostAuto
	}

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
		var best *LocatedSession
		for _, cand := range []*LocatedSession{agLoc, dshLoc, claudeLoc, codexLoc} {
			if cand == nil {
				continue
			}
			if best == nil || betterAutoLocated(cand, best) {
				best = cand
			}
		}
		if best != nil {
			return best, ""
		}
		return nil, fmt.Sprintf("no matching session for cwd (antigravity: %s; dsh: %s; claude-code: %s; codex: %s)",
			agReason, dshReason, claudeReason, codexReason)
	default:
		return nil, fmt.Sprintf("unsupported host %q", host)
	}
}

func betterAutoLocated(a, b *LocatedSession) bool {
	if a.ExactMatch != b.ExactMatch {
		return a.ExactMatch
	}
	return a.ModTime.After(b.ModTime)
}

func defaultClaudeProjectsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "projects")
}

func defaultCodexSessionsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex", "sessions")
}

func defaultAntigravityDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity-cli")
}

func defaultDSHSessionsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".dsh", "sessions")
}

func locateAntigravitySession(ctx context.Context, overrideDir, canonicalCWD string) (*LocatedSession, string) {
	baseDir := overrideDir
	if baseDir == "" {
		baseDir = defaultAntigravityDir()
	}
	if baseDir == "" {
		return nil, "antigravity directory unavailable"
	}
	brainDir := filepath.Join(baseDir, "brain")
	dbPath := filepath.Join(baseDir, "conversation_summaries.db")

	if _, err := os.Stat(dbPath); err == nil {
		loc, err := queryAntigravitySQLite(ctx, dbPath, brainDir, canonicalCWD)
		if err == nil && loc != nil {
			return loc, ""
		}
		if err == nil {
			return nil, "no antigravity conversation matches cwd"
		}
		// Fall through to filesystem scan if SQLite failed.
	}

	// Fallback: scan brain/*/.system_generated/logs/transcript.jsonl if SQLite is absent/locked.
	matches, err := filepath.Glob(filepath.Join(brainDir, "*", ".system_generated", "logs", "transcript.jsonl"))
	if err != nil || len(matches) == 0 {
		return nil, "no antigravity transcripts found"
	}
	type cand struct {
		path  string
		cid   string
		mtime time.Time
		size  int64
	}
	cands := make([]cand, 0, len(matches))
	for _, p := range matches {
		info, err := os.Stat(p)
		if err != nil || info.Size() == 0 {
			continue
		}
		cands = append(cands, cand{
			path:  p,
			cid:   inferSessionIDFromPath(HostAntigravity, p),
			mtime: info.ModTime(),
			size:  info.Size(),
		})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mtime.After(cands[j].mtime) })
	limit := min(len(cands), 20)
	for _, c := range cands[:limit] {
		if headContainsPath(c.path, canonicalCWD) {
			return &LocatedSession{
				Host:       HostAntigravity,
				SessionID:  c.cid,
				Path:       c.path,
				ModTime:    c.mtime,
				ExactMatch: false,
			}, ""
		}
	}
	return nil, "no antigravity transcript matched cwd"
}

func queryAntigravitySQLite(ctx context.Context, dbPath, brainDir, canonicalCWD string) (*LocatedSession, error) {
	// Open strictly read-only. Try normal ro first (sees live WAL), fallback to immutable=1.
	db, err := openSQLiteReadOnly(dbPath, false)
	if err != nil {
		db, err = openSQLiteReadOnly(dbPath, true)
		if err != nil {
			return nil, err
		}
	}
	defer db.Close()

	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := db.QueryContext(cctx, `
		SELECT conversation_id, title, workspace_uris, step_count, parent_conversation_id, killed
		FROM conversation_summaries
		ORDER BY last_modified_time DESC
		LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var best *agCandidate

	for rows.Next() {
		var cid, title, urisJSON, parent string
		var stepCount int
		var killed bool
		if err := rows.Scan(&cid, &title, &urisJSON, &stepCount, &parent, &killed); err != nil {
			continue
		}
		rank := matchWorkspaceURIs(urisJSON, canonicalCWD)
		if rank == 0 {
			continue
		}
		tpath := filepath.Join(brainDir, cid, ".system_generated", "logs", "transcript.jsonl")
		info, err := os.Stat(tpath)
		if err != nil || info.Size() == 0 {
			continue
		}
		cur := &agCandidate{
			loc: LocatedSession{
				Host:         HostAntigravity,
				SessionID:    cid,
				Path:         tpath,
				Title:        title,
				WorkspaceCWD: firstNonPluginWorkspacePath(urisJSON),
				ModTime:      info.ModTime(),
				ExactMatch:   rank == 3,
			},
			rank:        rank,
			isSubagent:  strings.TrimSpace(parent) != "",
			killed:      killed,
			stepCount:   stepCount,
			transcriptB: info.Size(),
		}
		if best == nil || betterAntigravityCandidate(cur, best) {
			best = cur
		}
	}
	if best == nil {
		return nil, nil
	}
	return &best.loc, nil
}

// locateActiveAntigravitySessionSince is a bounded fallback used only when
// Antigravity launched `gateway serve` inside its plugin installation directory
// and the parent process CWD could not be read (e.g. non-Linux hosts). It picks
// the most recently updated non-subagent, non-killed conversation updated on or
// after minModTime and returns its decoded workspace_uris[0] as WorkspaceCWD.
func locateActiveAntigravitySessionSince(ctx context.Context, overrideDir string, minModTime time.Time) (*LocatedSession, string) {
	baseDir := overrideDir
	if baseDir == "" {
		baseDir = defaultAntigravityDir()
	}
	if baseDir == "" {
		return nil, "antigravity directory unavailable"
	}
	brainDir := filepath.Join(baseDir, "brain")
	dbPath := filepath.Join(baseDir, "conversation_summaries.db")
	if _, err := os.Stat(dbPath); err != nil {
		return nil, "antigravity conversation_summaries.db not found"
	}

	db, err := openSQLiteReadOnly(dbPath, false)
	if err != nil {
		db, err = openSQLiteReadOnly(dbPath, true)
		if err != nil {
			return nil, fmt.Sprintf("open antigravity db: %v", err)
		}
	}
	defer db.Close()

	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := db.QueryContext(cctx, `
		SELECT conversation_id, title, workspace_uris, step_count, last_modified_time, parent_conversation_id, killed
		FROM conversation_summaries
		ORDER BY last_modified_time DESC
		LIMIT 50`)
	if err != nil {
		return nil, fmt.Sprintf("query antigravity db: %v", err)
	}
	defer rows.Close()

	var best *agCandidate
	for rows.Next() {
		var cid, title, urisJSON, lastModRaw, parent string
		var stepCount int
		var killed bool
		if err := rows.Scan(&cid, &title, &urisJSON, &stepCount, &lastModRaw, &parent, &killed); err != nil {
			continue
		}
		if strings.TrimSpace(parent) != "" || killed {
			continue
		}
		wsCWD := firstNonPluginWorkspacePath(urisJSON)
		if wsCWD == "" {
			continue
		}
		tpath := filepath.Join(brainDir, cid, ".system_generated", "logs", "transcript.jsonl")
		info, err := os.Stat(tpath)
		if err != nil || info.Size() == 0 {
			continue
		}
		active := minModTime.IsZero() || !info.ModTime().Before(minModTime)
		if !active && strings.TrimSpace(lastModRaw) != "" {
			if parsedMod, perr := parseFlexibleTimestamp(lastModRaw); perr == nil && !parsedMod.Before(minModTime) {
				active = true
			}
		}
		if !active {
			continue
		}
		cur := &agCandidate{
			loc: LocatedSession{
				Host:         HostAntigravity,
				SessionID:    cid,
				Path:         tpath,
				Title:        title,
				WorkspaceCWD: wsCWD,
				ModTime:      info.ModTime(),
				ExactMatch:   false,
			},
			rank:        3,
			stepCount:   stepCount,
			transcriptB: info.Size(),
		}
		if best == nil || betterAntigravityCandidate(cur, best) {
			best = cur
		}
	}
	if best == nil {
		return nil, "no active antigravity conversation found since observer start"
	}
	return &best.loc, ""
}

func firstNonPluginWorkspacePath(urisJSON string) string {
	var uris []string
	if err := json.Unmarshal([]byte(urisJSON), &uris); err != nil {
		return ""
	}
	for _, raw := range uris {
		p := fileURIToPath(raw)
		if p == "" {
			continue
		}
		cp := canonicalPath(p)
		if cp == "" || IsPluginInstallDir(cp) {
			continue
		}
		return cp
	}
	return ""
}

func parseFlexibleTimestamp(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05"} {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts, nil
		}
	}
	return time.Time{}, errors.New("unrecognized timestamp")
}

type agCandidate struct {
	loc         LocatedSession
	rank        int
	isSubagent  bool
	killed      bool
	stepCount   int
	transcriptB int64
}

func betterAntigravityCandidate(a, b *agCandidate) bool {
	if a.isSubagent != b.isSubagent {
		return !a.isSubagent
	}
	if a.rank != b.rank {
		return a.rank > b.rank
	}
	if a.killed != b.killed {
		return !a.killed
	}
	if !a.loc.ModTime.Equal(b.loc.ModTime) {
		return a.loc.ModTime.After(b.loc.ModTime)
	}
	return a.transcriptB > b.transcriptB
}

func openSQLiteReadOnly(path string, immutable bool) (*sql.DB, error) {
	slashed := filepath.ToSlash(filepath.Clean(path))
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	q := "mode=ro&_pragma=busy_timeout(1500)&_pragma=query_only(1)"
	if immutable {
		q += "&immutable=1"
	}
	uri := (&url.URL{Scheme: "file", Path: slashed, RawQuery: q}).String()
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func matchWorkspaceURIs(urisJSON, canonicalCWD string) int {
	var uris []string
	if err := json.Unmarshal([]byte(urisJSON), &uris); err != nil {
		return 0
	}
	best := 0
	for _, raw := range uris {
		p := fileURIToPath(raw)
		if p == "" {
			continue
		}
		canonicalWorkspace := canonicalPath(p)
		rank := comparePathMatch(canonicalWorkspace, canonicalCWD)
		if rank == 2 && isGenericAncestorDir(canonicalWorkspace) {
			continue
		}
		if rank > best {
			best = rank
		}
	}
	return best
}

func fileURIToPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(raw), "file://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		p := u.Path
		// Handle both RFC 8089 file:///C:/... (u.Host=="", u.Path=="/C:/...")
		// and two-slash file://C:/... (u.Host=="C:", u.Path=="/..."), plus
		// percent-encoded colons (%3A decoded by url.Parse).
		if isWindowsDriveHost(u.Host) {
			p = u.Host + p
		} else if len(p) >= 3 && p[0] == '/' && isWindowsDrivePrefix(p[1:]) {
			p = p[1:]
		}
		return filepath.FromSlash(p)
	}
	return raw
}

func isWindowsDriveHost(host string) bool {
	return len(host) == 2 && host[1] == ':' &&
		((host[0] >= 'a' && host[0] <= 'z') || (host[0] >= 'A' && host[0] <= 'Z'))
}

func isWindowsDrivePrefix(s string) bool {
	return len(s) >= 2 && s[1] == ':' &&
		((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z'))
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

func headContainsPath(filePath, needle string) bool {
	f, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 64*1024)
	n, _ := f.Read(buf)
	if n <= 0 {
		return false
	}
	content := string(buf[:n])
	if strings.Contains(content, needle) {
		return true
	}
	if runtime.GOOS == "windows" {
		lower := strings.ToLower(content)
		canon := canonicalPath(needle)
		for _, cand := range []string{
			canon,
			filepath.ToSlash(canon),
			strings.ReplaceAll(canon, `\`, `\\`),
			filepath.ToSlash(needle),
			strings.ReplaceAll(needle, `\`, `\\`),
		} {
			if cand != "" && strings.Contains(lower, strings.ToLower(cand)) {
				return true
			}
		}
	}
	return false
}

// encodeDSHProjectDir encodes an absolute path into DSH's ~/.dsh/sessions directory name:
// e.g. /home/alice/projects/recalldock -> --home-alice-projects-recalldock--
// Spaces and non-ASCII/special characters use ~XXXX (4 lowercase hex digits).
func encodeDSHProjectDir(absPath string) string {
	slashed := filepath.ToSlash(filepath.Clean(absPath))
	var b strings.Builder
	b.WriteByte('-')
	for _, r := range slashed {
		switch {
		case r == '/':
			b.WriteByte('-')
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-':
			b.WriteRune(r)
		default:
			fmt.Fprintf(&b, "~%04x", r)
		}
	}
	b.WriteString("--")
	return b.String()
}

func locateDSHSession(overrideDir, canonicalCWD string) (*LocatedSession, string) {
	rootDir := overrideDir
	if rootDir == "" {
		rootDir = defaultDSHSessionsDir()
	}
	if rootDir == "" {
		return nil, "dsh sessions directory unavailable"
	}
	if _, err := os.Stat(rootDir); err != nil {
		return nil, "dsh sessions directory not found"
	}

	// 1. Fast path: check encoded cwd and up to 4 ancestor directories.
	cur := canonicalCWD
	for depth := 0; depth < 5 && cur != "" && cur != string(filepath.Separator); depth++ {
		if depth > 0 && isGenericAncestorDir(cur) {
			break
		}
		projDir := filepath.Join(rootDir, encodeDSHProjectDir(cur))
		if loc := newestDSHSessionInDir(projDir, canonicalCWD, depth == 0); loc != nil {
			return loc, ""
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}

	// 2. Fallback: inspect up to 30 most-recently-modified project directories by reading session line 1 cwd.
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		return nil, fmt.Sprintf("read dsh sessions dir: %v", err)
	}
	type dirItem struct {
		path  string
		mtime time.Time
	}
	dirs := make([]dirItem, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		dirs = append(dirs, dirItem{path: filepath.Join(rootDir, e.Name()), mtime: info.ModTime()})
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mtime.After(dirs[j].mtime) })

	var best *LocatedSession
	bestRank := 0
	limit := min(len(dirs), 30)
	for _, d := range dirs[:limit] {
		loc, rank := matchDSHSessionDirByHeader(d.path, canonicalCWD)
		if loc == nil || rank == 0 {
			continue
		}
		if best == nil || rank > bestRank || (rank == bestRank && loc.ModTime.After(best.ModTime)) {
			best = loc
			bestRank = rank
		}
	}
	if best == nil {
		return nil, "no dsh session matches cwd"
	}
	return best, ""
}

func newestDSHSessionInDir(projDir, canonicalCWD string, exactHint bool) *LocatedSession {
	info, err := os.Stat(projDir)
	if err != nil || !info.IsDir() {
		return nil
	}
	files, err := filepath.Glob(filepath.Join(projDir, "*", "session*.jsonl.zstd"))
	if err != nil || len(files) == 0 {
		return nil
	}
	type item struct {
		path  string
		mtime time.Time
		size  int64
	}
	items := make([]item, 0, len(files))
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil || st.Size() == 0 {
			continue
		}
		items = append(items, item{path: f, mtime: st.ModTime(), size: st.Size()})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mtime.After(items[j].mtime) })

	// Prefer top-level (delegationDepth == 0) non-trivial sessions.
	var fallback *LocatedSession
	for _, it := range items {
		hdr, err := peekDSHSessionHeader(it.path)
		if err != nil {
			continue
		}
		rank := comparePathMatch(canonicalPath(hdr.CWD), canonicalCWD)
		if hdr.CWD != "" && rank == 0 {
			continue
		}
		sid := hdr.ID
		if sid == "" {
			sid = inferSessionIDFromPath(HostDSH, it.path)
		}
		loc := &LocatedSession{
			Host:         HostDSH,
			SessionID:    sid,
			Path:         it.path,
			WorkspaceCWD: resolveSessionWorkspaceCWD(hdr.CWD),
			ModTime:      it.mtime,
			ExactMatch:   exactHint || rank == 3,
		}
		if hdr.DelegationDepth == 0 {
			return loc
		}
		if fallback == nil {
			fallback = loc
		}
	}
	return fallback
}

func matchDSHSessionDirByHeader(projDir, canonicalCWD string) (*LocatedSession, int) {
	files, err := filepath.Glob(filepath.Join(projDir, "*", "session*.jsonl.zstd"))
	if err != nil || len(files) == 0 {
		return nil, 0
	}
	sort.Slice(files, func(i, j int) bool {
		si, _ := os.Stat(files[i])
		sj, _ := os.Stat(files[j])
		if si == nil || sj == nil {
			return false
		}
		return si.ModTime().After(sj.ModTime())
	})
	for _, f := range files[:min(len(files), 3)] {
		hdr, err := peekDSHSessionHeader(f)
		if err != nil || hdr.CWD == "" {
			continue
		}
		rank := comparePathMatch(canonicalPath(hdr.CWD), canonicalCWD)
		if rank == 0 || (rank == 2 && isGenericAncestorDir(hdr.CWD)) {
			return nil, 0 // All sessions in this projDir share the same cwd.
		}
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		sid := hdr.ID
		if sid == "" {
			sid = inferSessionIDFromPath(HostDSH, f)
		}
		if hdr.DelegationDepth == 0 {
			return &LocatedSession{
				Host:         HostDSH,
				SessionID:    sid,
				Path:         f,
				WorkspaceCWD: resolveSessionWorkspaceCWD(hdr.CWD),
				ModTime:      st.ModTime(),
				ExactMatch:   rank == 3,
			}, rank
		}
	}
	return nil, 0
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

// shouldAdoptDSHWorkspaceCWD reports whether a located DSH session's
// WorkspaceCWD may refine requestedCWD. It allows refining downward to a more
// specific descendant workspace (for example when DSH MCP launches in $HOME
// while the active session runs in $HOME/projects/foo) or escaping a plugin
// install directory, while preventing ancestor sessions (such as /tmp or a
// parent directory) from hijacking an explicit project CWD.
func shouldAdoptDSHWorkspaceCWD(requestedCWD, workspaceCWD string) bool {
	if workspaceCWD == "" || IsPluginInstallDir(workspaceCWD) {
		return false
	}
	if requestedCWD == "" || IsPluginInstallDir(requestedCWD) {
		return true
	}
	return comparePathMatch(workspaceCWD, requestedCWD) == 1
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

type dshSessionHeader struct {
	Type            string `json:"type"`
	ID              string `json:"id"`
	CWD             string `json:"cwd"`
	DelegationDepth int    `json:"delegationDepth"`
}

func peekDSHSessionHeader(path string) (dshSessionHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return dshSessionHeader{}, err
	}
	defer f.Close()
	dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(128<<20))
	if err != nil {
		return dshSessionHeader{}, err
	}
	defer dec.Close()

	br := bufio.NewReaderSize(dec, 16*1024)
	line, oversized, err := readLineBounded(br, 64*1024)
	if err != nil && len(line) == 0 {
		return dshSessionHeader{}, err
	}
	if oversized {
		return dshSessionHeader{}, errors.New("oversized session header line")
	}
	var hdr dshSessionHeader
	if err := json.Unmarshal(line, &hdr); err != nil {
		return dshSessionHeader{}, err
	}
	return hdr, nil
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

// encodeClaudeProjectDir encodes an absolute path into Claude Code's
// ~/.claude/projects/<dir> naming convention (e.g. /home/alice/projects/recalldock
// -> -home-alice-projects-recalldock).
func encodeClaudeProjectDir(absPath string) string {
	slashed := filepath.ToSlash(filepath.Clean(absPath))
	var b strings.Builder
	b.Grow(len(slashed))
	for _, r := range slashed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

type claudeSessionMeta struct {
	CWD       string
	SessionID string
}

func peekClaudeSessionMeta(path string) claudeSessionMeta {
	f, err := os.Open(path)
	if err != nil {
		return claudeSessionMeta{}
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 32*1024)
	var meta claudeSessionMeta
	for i := 0; i < 36; i++ {
		line, oversized, err := readLineBounded(br, maxLineBytes)
		if len(line) > 0 && !oversized {
			var probe struct {
				CWD       string `json:"cwd"`
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(line, &probe) == nil {
				if meta.CWD == "" && strings.TrimSpace(probe.CWD) != "" {
					meta.CWD = strings.TrimSpace(probe.CWD)
				}
				if meta.SessionID == "" && strings.TrimSpace(probe.SessionID) != "" {
					meta.SessionID = strings.TrimSpace(probe.SessionID)
				}
				if meta.CWD != "" && meta.SessionID != "" {
					return meta
				}
			}
		}
		if err != nil {
			break
		}
	}
	return meta
}

func locateClaudeSession(overrideDir, canonicalCWD string) (*LocatedSession, string) {
	rootDir := overrideDir
	if rootDir == "" {
		rootDir = defaultClaudeProjectsDir()
	}
	if rootDir == "" {
		return nil, "claude projects directory unavailable"
	}
	if _, err := os.Stat(rootDir); err != nil {
		return nil, "claude projects directory not found"
	}

	// 1. Fast path: check encoded cwd and up to 3 ancestor directories.
	cur := canonicalCWD
	for depth := 0; depth < 4 && cur != "" && cur != string(filepath.Separator); depth++ {
		if depth > 0 && isGenericAncestorDir(cur) {
			break
		}
		projDir := filepath.Join(rootDir, encodeClaudeProjectDir(cur))
		if loc, _ := newestClaudeSessionInDir(projDir, canonicalCWD, depth == 0); loc != nil {
			return loc, ""
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}

	// 2. Fallback: scan up to 30 most-recently-modified project dirs by peeking top-level cwd.
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		return nil, fmt.Sprintf("read claude projects dir: %v", err)
	}
	type dirItem struct {
		path  string
		mtime time.Time
	}
	dirs := make([]dirItem, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		dirs = append(dirs, dirItem{path: filepath.Join(rootDir, e.Name()), mtime: info.ModTime()})
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mtime.After(dirs[j].mtime) })

	var best *LocatedSession
	bestRank := 0
	for _, d := range dirs[:min(len(dirs), 30)] {
		loc, rank := newestClaudeSessionInDir(d.path, canonicalCWD, false)
		if loc == nil || rank == 0 {
			continue
		}
		if best == nil || rank > bestRank || (rank == bestRank && loc.ModTime.After(best.ModTime)) {
			best = loc
			bestRank = rank
		}
	}
	if best == nil {
		return nil, "no claude-code session matches cwd"
	}
	return best, ""
}

func newestClaudeSessionInDir(projDir, canonicalCWD string, exactHint bool) (*LocatedSession, int) {
	info, err := os.Stat(projDir)
	if err != nil || !info.IsDir() {
		return nil, 0
	}
	// Glob only top-level *.jsonl so <uuid>/subagents/agent-*.jsonl are strictly excluded.
	files, err := filepath.Glob(filepath.Join(projDir, "*.jsonl"))
	if err != nil || len(files) == 0 {
		return nil, 0
	}
	type item struct {
		path  string
		mtime time.Time
	}
	items := make([]item, 0, len(files))
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil || st.IsDir() || st.Size() == 0 {
			continue
		}
		items = append(items, item{path: f, mtime: st.ModTime()})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mtime.After(items[j].mtime) })

	for _, it := range items[:min(len(items), 10)] {
		meta := peekClaudeSessionMeta(it.path)
		rank := 0
		wsCWD := ""
		if meta.CWD != "" {
			wsCWD = canonicalPath(meta.CWD)
			rank = comparePathMatch(wsCWD, canonicalCWD)
			if rank == 2 && isGenericAncestorDir(wsCWD) {
				continue
			}
			if rank == 0 {
				continue
			}
		} else if !exactHint {
			continue
		} else {
			rank = 2
		}
		sid := meta.SessionID
		if sid == "" {
			sid = inferSessionIDFromPath(HostClaudeCode, it.path)
		}
		return &LocatedSession{
			Host:         HostClaudeCode,
			SessionID:    sid,
			Path:         it.path,
			WorkspaceCWD: wsCWD,
			ModTime:      it.mtime,
			ExactMatch:   rank == 3,
		}, rank
	}
	return nil, 0
}

type codexSessionMeta struct {
	CWD       string
	Roots     []string
	SessionID string
	Source    string
}

func peekCodexSessionMeta(path string) codexSessionMeta {
	f, err := os.Open(path)
	if err != nil {
		return codexSessionMeta{}
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 32*1024)
	var meta codexSessionMeta
	for i := 0; i < 12; i++ {
		line, oversized, err := readLineBounded(br, maxLineBytes)
		if len(line) > 0 && !oversized {
			var probe struct {
				Type    string `json:"type"`
				Payload struct {
					ID                    string   `json:"id"`
					SessionID             string   `json:"session_id"`
					CWD                   string   `json:"cwd"`
					Source                string   `json:"source"`
					RuntimeWorkspaceRoots []string `json:"runtime_workspace_roots"`
					ThreadSettings        struct {
						CWD string `json:"cwd"`
					} `json:"thread_settings"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &probe) == nil {
				switch probe.Type {
				case "session_meta":
					if meta.CWD == "" && strings.TrimSpace(probe.Payload.CWD) != "" {
						meta.CWD = strings.TrimSpace(probe.Payload.CWD)
					}
					if len(meta.Roots) == 0 && len(probe.Payload.RuntimeWorkspaceRoots) > 0 {
						meta.Roots = probe.Payload.RuntimeWorkspaceRoots
					}
					if meta.SessionID == "" {
						meta.SessionID = firstNonEmptyString(probe.Payload.SessionID, probe.Payload.ID)
					}
					if meta.Source == "" {
						meta.Source = strings.TrimSpace(probe.Payload.Source)
					}
				case "turn_context":
					if meta.CWD == "" && strings.TrimSpace(probe.Payload.CWD) != "" {
						meta.CWD = strings.TrimSpace(probe.Payload.CWD)
					}
				case "event_msg":
					if meta.CWD == "" && strings.TrimSpace(probe.Payload.ThreadSettings.CWD) != "" {
						meta.CWD = strings.TrimSpace(probe.Payload.ThreadSettings.CWD)
					}
				}
				if meta.CWD != "" && meta.SessionID != "" {
					return meta
				}
			}
		}
		if err != nil {
			break
		}
	}
	return meta
}

func locateCodexSession(overrideDir, canonicalCWD string) (*LocatedSession, string) {
	rootDir := overrideDir
	if rootDir == "" {
		rootDir = defaultCodexSessionsDir()
	}
	if rootDir == "" {
		return nil, "codex sessions directory unavailable"
	}
	if _, err := os.Stat(rootDir); err != nil {
		return nil, "codex sessions directory not found"
	}

	type item struct {
		path  string
		mtime time.Time
	}
	var items []item
	_ = filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if strings.EqualFold(d.Name(), "archived_sessions") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl") {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || info.Size() == 0 {
			return nil
		}
		items = append(items, item{path: p, mtime: info.ModTime()})
		return nil
	})
	if len(items) == 0 {
		return nil, "no codex rollout sessions found"
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mtime.After(items[j].mtime) })

	var best *LocatedSession
	bestRank := 0
	bestSubagent := true
	for _, it := range items[:min(len(items), 50)] {
		meta := peekCodexSessionMeta(it.path)
		rank := 0
		wsCWD := ""
		if meta.CWD != "" {
			cp := canonicalPath(meta.CWD)
			if r := comparePathMatch(cp, canonicalCWD); r > rank {
				if r != 2 || !isGenericAncestorDir(cp) {
					rank = r
					wsCWD = cp
				}
			}
		}
		for _, root := range meta.Roots {
			if strings.TrimSpace(root) == "" {
				continue
			}
			cp := canonicalPath(root)
			if r := comparePathMatch(cp, canonicalCWD); r > rank {
				if r != 2 || !isGenericAncestorDir(cp) {
					rank = r
					wsCWD = cp
				}
			}
		}
		if rank == 0 {
			continue
		}
		isSubagent := strings.Contains(strings.ToLower(meta.Source), "subagent")
		sid := meta.SessionID
		if sid == "" {
			sid = inferSessionIDFromPath(HostCodex, it.path)
		}
		loc := &LocatedSession{
			Host:         HostCodex,
			SessionID:    sid,
			Path:         it.path,
			WorkspaceCWD: wsCWD,
			ModTime:      it.mtime,
			ExactMatch:   rank == 3,
		}
		if best == nil ||
			(isSubagent != bestSubagent && !isSubagent) ||
			(isSubagent == bestSubagent && rank > bestRank) ||
			(isSubagent == bestSubagent && rank == bestRank && loc.ModTime.After(best.ModTime)) {
			best = loc
			bestRank = rank
			bestSubagent = isSubagent
		}
	}
	if best == nil {
		return nil, "no codex session matches cwd"
	}
	return best, ""
}
