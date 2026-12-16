package workcapture

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func defaultClaudeProjectsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "projects")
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
