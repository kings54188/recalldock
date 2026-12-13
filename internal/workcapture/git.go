package workcapture

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	gitCommandTimeout = 2 * time.Second
	maxGitStatusLines = 30
	maxGitDiffLines   = 25
)

// collectGitSnapshot gathers read-only Git metadata using --no-optional-locks
// so it never writes index locks. Non-Git directories degrade gracefully.
func collectGitSnapshot(ctx context.Context, cwd string) *GitSnapshot {
	snap := &GitSnapshot{}
	if strings.TrimSpace(cwd) == "" {
		snap.Reason = "empty working directory"
		return snap
	}
	if !hasGitRepoAncestor(cwd) {
		snap.Reason = "not a git repository"
		return snap
	}
	if _, err := exec.LookPath("git"); err != nil {
		snap.Reason = "git binary unavailable"
		return snap
	}
	inside, err := runGitReadOnly(ctx, cwd, "rev-parse", "--is-inside-work-tree")
	if err != nil || strings.TrimSpace(inside) != "true" {
		snap.Reason = "not a git repository"
		return snap
	}
	snap.Available = true

	if branch, err := runGitReadOnly(ctx, cwd, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
		snap.Branch = strings.TrimSpace(branch)
	} else if symBranch, symErr := runGitReadOnly(ctx, cwd, "symbolic-ref", "--short", "HEAD"); symErr == nil {
		snap.Branch = strings.TrimSpace(symBranch)
	}
	if head, err := runGitReadOnly(ctx, cwd, "rev-parse", "--short", "HEAD"); err == nil {
		snap.HeadShort = strings.TrimSpace(head)
	} else {
		snap.HeadShort = "(unborn)"
	}
	if statusOut, err := runGitReadOnly(ctx, cwd, "status", "--short"); err == nil {
		snap.Status = splitTrimBoundedLines(statusOut, maxGitStatusLines)
	}
	if diffOut, err := runGitReadOnly(ctx, cwd, "diff", "--stat"); err == nil {
		snap.DiffStat = splitTrimBoundedLines(diffOut, maxGitDiffLines)
	}
	return snap
}

func hasGitRepoAncestor(cwd string) bool {
	if strings.TrimSpace(os.Getenv("GIT_DIR")) != "" {
		return true
	}
	cur := filepath.Clean(cwd)
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

func runGitReadOnly(ctx context.Context, cwd string, gitArgs ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, gitCommandTimeout)
	defer cancel()
	args := make([]string, 0, len(gitArgs)+3)
	args = append(args, "-C", cwd, "--no-optional-locks")
	args = append(args, gitArgs...)
	cmd := exec.CommandContext(cctx, "git", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return "", cctx.Err()
		}
		return "", err
	}
	return stdout.String(), nil
}

func splitTrimBoundedLines(raw string, maxLines int) []string {
	raw = strings.TrimRight(raw, "\r\n")
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, min(len(lines), maxLines+1))
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if len(out) >= maxLines {
			remaining := len(lines) - i
			if remaining > 0 {
				out = append(out, "... ("+itoa(remaining)+" more lines omitted)")
			}
			break
		}
		out = append(out, line)
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
