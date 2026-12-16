package workcapture

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"recalldock.local/recalldock/internal/opsstore"
)

// B2-01: When the caller explicitly passes a concrete project directory as
// opts.CWD, finding an unrelated DSH session on an ancestor directory (such as
// /tmp or a parent workspace) must NOT overwrite card.CWD with the ancestor's
// WorkspaceCWD or persist the snapshot under the ancestor root.
func TestB2_01_CaptureDoesNotHijackExplicitCWDWithAncestorDSHSession(t *testing.T) {
	ancestor := t.TempDir()
	projectCWD := filepath.Join(ancestor, "explicit-project")
	if err := os.MkdirAll(projectCWD, 0o755); err != nil {
		t.Fatal(err)
	}
	dshRoot := t.TempDir()

	sid := "session-dsh-ancestor-001"
	lines := []string{
		`{"type":"session","id":` + strconvQuote(sid) + `,"cwd":` + strconvQuote(ancestor) + `,"delegationDepth":0}`,
		`{"type":"user/message","seq":1,"time":1,"data":{"source":{"kind":"user"},"content":[{"type":"text","text":"Ancestor scratch session"}]}}`,
	}
	createDSHFixture(t, dshRoot, sid, ancestor, lines)

	for _, host := range []string{HostAuto, HostDSH} {
		t.Run("host_"+host, func(t *testing.T) {
			card, err := Capture(context.Background(), CaptureOptions{
				CWD:            projectCWD,
				Host:           host,
				Lane:           "snap-lane",
				DSHSessionsDir: dshRoot,
			})
			if err != nil {
				t.Fatalf("Capture(%s) failed: %v", host, err)
			}
			if canonicalPath(card.CWD) != canonicalPath(projectCWD) {
				t.Fatalf("Capture(%s) hijacked explicit CWD: got %q, want %q (ancestor=%q)", host, card.CWD, projectCWD, ancestor)
			}
		})
	}

	t.Run("capture_and_save_persists_under_explicit_cwd", func(t *testing.T) {
		dataDir := t.TempDir()
		ops, err := opsstore.Open(dataDir, true)
		if err != nil {
			t.Fatalf("opsstore.Open: %v", err)
		}
		defer ops.Close()

		card, saved, err := CaptureAndSave(context.Background(), ops, CaptureOptions{
			CWD:            projectCWD,
			Host:           HostAuto,
			Lane:           "snap-lane",
			DSHSessionsDir: dshRoot,
		})
		if err != nil {
			t.Fatalf("CaptureAndSave: %v", err)
		}
		if canonicalPath(card.CWD) != canonicalPath(projectCWD) || canonicalPath(saved.Root) != canonicalPath(projectCWD) {
			t.Fatalf("CaptureAndSave persisted under wrong root: card.CWD=%q saved.Root=%q want=%q", card.CWD, saved.Root, projectCWD)
		}
		if _, err := ops.ReadDeterministicSnapshot(context.Background(), projectCWD, "snap-lane"); err != nil {
			t.Fatalf("ReadDeterministicSnapshot(%q, snap-lane) failed: %v", projectCWD, err)
		}
		if snap, err := ops.ReadDeterministicSnapshot(context.Background(), ancestor, "snap-lane"); !errors.Is(err, opsstore.ErrNotFound) {
			t.Fatalf("snapshot leaked to ancestor root %q: snap=%+v err=%v", ancestor, snap, err)
		}
	})
}
