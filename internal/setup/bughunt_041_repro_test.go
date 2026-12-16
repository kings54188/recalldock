package setup

import (
	"strings"
	"testing"
)

// BUG-13: Codex postInstall instructions must not contain stale upstream
// Gentleman-Programming / engram@engram installation commands.
func TestBug13_CodexPostInstallHasNoUpstreamEngramReferences(t *testing.T) {
	var codex *agentAdapter
	for _, a := range agentAdapters() {
		if a.slug == "codex" {
			aa := a
			codex = &aa
			break
		}
	}
	if codex == nil {
		t.Fatal("codex agent adapter not found")
	}
	for _, line := range codex.postInstall {
		if strings.Contains(line, "Gentleman-Programming") || strings.Contains(line, "engram@engram") {
			t.Fatalf("codex postInstall still contains upstream engram reference: %q", line)
		}
	}
}
