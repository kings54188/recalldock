package workcapture

import (
	"bufio"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func defaultCodexSessionsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex", "sessions")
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
