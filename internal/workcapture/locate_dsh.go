package workcapture

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

func defaultDSHSessionsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".dsh", "sessions")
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
