package workcapture

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

func defaultAntigravityDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity-cli")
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
	if err := rows.Err(); err != nil {
		return nil, err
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
	if err := rows.Err(); err != nil {
		return nil, fmt.Sprintf("iterate antigravity db: %v", err)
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
