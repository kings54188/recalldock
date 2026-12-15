package externalimport

import (
	"os"
	"path/filepath"
	"recalldock.local/recalldock/internal/store"
	"testing"
)

func TestParseJSONChatGPTAndClaude(t *testing.T) {
	cases := []struct{ name, body, title, message string }{
		{"chatgpt", `[{"title":"synthetic chat","create_time":1700000000,"mapping":{"u":{"message":{"author":{"role":"user"},"content":{"parts":["hello synthetic"]}}},"a":{"message":{"author":{"role":"assistant"},"content":{"parts":["fixture reply"]}}}}}]`, "synthetic chat", "fixture reply"},
		{"claude", `[{"uuid":"x","name":"Claude fixture","chat_messages":[{"sender":"human","text":"hello claude"},{"sender":"assistant","text":"synthetic answer"}]}]`, "Claude fixture", "synthetic answer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := ParseJSON([]byte(tc.body), tc.name)
			if err != nil {
				t.Fatal(err)
			}
			if len(d.Sessions) != 1 || len(d.Observations) != 1 || d.Observations[0].Title != tc.title || !contains(d.Observations[0].Content, tc.message) {
				t.Fatalf("unexpected import: %+v", d)
			}
			again, err := ParseJSON([]byte(tc.body), tc.name)
			if err != nil || d.Observations[0].SyncID != again.Observations[0].SyncID {
				t.Fatal("import identity is not deterministic")
			}
		})
	}
	d, err := ParseJSON([]byte(cases[0].body), cases[0].name)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.New(store.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	result, err := s.Import(d)
	if err != nil {
		t.Fatal(err)
	}
	if result.SessionsImported != 1 || result.ObservationsImported != 1 {
		t.Fatalf("unexpected import result: %+v", result)
	}
}

func TestParseMarkdownBatch(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "b.md"), []byte("# Second\nsynthetic second"), 0600)
	_ = os.WriteFile(filepath.Join(dir, "a.md"), []byte("# First\nsynthetic first"), 0600)
	_ = os.WriteFile(filepath.Join(dir, "skip.txt"), []byte("ignore"), 0600)
	d, err := ParseMarkdownBatch(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Observations) != 2 || d.Observations[0].Title != "First" || d.Observations[1].Title != "Second" {
		t.Fatalf("unexpected batch: %+v", d.Observations)
	}
}
func contains(s, part string) bool {
	for i := 0; i+len(part) <= len(s); i++ {
		if s[i:i+len(part)] == part {
			return true
		}
	}
	return false
}
