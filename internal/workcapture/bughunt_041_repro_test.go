package workcapture

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"recalldock.local/recalldock/internal/privacy"
)

// BUG-12 (item 6): A freshly initialized git repository with no commits has an
// unborn branch, not a detached HEAD. work capture must not render it as
// "Branch: (detached)".
func TestBug12_UnbornGitRepoNotRenderedAsDetached(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, string(out))
	}

	snap := collectGitSnapshot(context.Background(), dir)
	if !snap.Available {
		t.Fatalf("expected git snapshot to be available, reason=%q", snap.Reason)
	}
	if snap.HeadShort != "(unborn)" {
		t.Fatalf("expected unborn HEAD, got %q", snap.HeadShort)
	}
	rendered, _ := buildGitSection(snap, newSanitizer(context.Background(), privacy.ScanOptions{}))
	if strings.Contains(rendered, "(detached)") {
		t.Fatalf("unborn git repo rendered as detached HEAD:\n%s", rendered)
	}
}
