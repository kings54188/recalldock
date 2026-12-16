package workcapture

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestGenericAncestorSessionsAreNotMatched(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	for _, ancestor := range []struct {
		name string
		path string
	}{{name: "home", path: home}, {name: "temp", path: os.TempDir()}} {
		t.Run(ancestor.name, func(t *testing.T) {
			target := filepath.Join(ancestor.path, "unrelated-new-project")
			for _, host := range []string{HostCodex, HostClaudeCode, HostAntigravity} {
				t.Run(host, func(t *testing.T) {
					if loc := locateGenericAncestorFixture(t, host, ancestor.path, target); loc != nil {
						t.Fatalf("matched generic ancestor session: %+v", loc)
					}
				})
			}
		})
	}

	t.Run("specific-parent-still-matches", func(t *testing.T) {
		ancestor := t.TempDir()
		target := filepath.Join(ancestor, "project")
		for _, host := range []string{HostCodex, HostClaudeCode, HostAntigravity} {
			t.Run(host, func(t *testing.T) {
				if loc := locateGenericAncestorFixture(t, host, ancestor, target); loc == nil {
					t.Fatal("specific ancestor session was not matched")
				}
			})
		}
	})
}

func locateGenericAncestorFixture(t *testing.T, host, workspace, target string) *LocatedSession {
	t.Helper()
	switch host {
	case HostAntigravity:
		uris, err := json.Marshal([]string{pathToFileURI(workspace)})
		if err != nil {
			t.Fatal(err)
		}
		if matchWorkspaceURIs(string(uris), canonicalPath(target)) == 0 {
			return nil
		}
		return &LocatedSession{Host: host}
	case HostClaudeCode:
		root := t.TempDir()
		projDir := filepath.Join(root, encodeClaudeProjectDir(workspace))
		if err := os.MkdirAll(projDir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(projDir, "session.jsonl")
		data, _ := json.Marshal(map[string]string{"cwd": workspace, "sessionId": "test-session"})
		if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		loc, _ := locateClaudeSession(root, canonicalPath(target))
		return loc
	case HostCodex:
		root := t.TempDir()
		path := filepath.Join(root, "rollout-test.jsonl")
		data, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]string{"id": "test-session", "cwd": workspace}})
		if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		loc, _ := locateCodexSession(root, canonicalPath(target))
		return loc
	default:
		t.Fatalf("unsupported host %q", host)
		return nil
	}
}
