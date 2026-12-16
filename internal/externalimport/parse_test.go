package externalimport

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"recalldock.local/recalldock/internal/store"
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

func TestParseJSONChatGPTFollowsParentChain(t *testing.T) {
	body := `[{"title":"ordered","current_node":"b-third","mapping":{"z-first":{"message":{"author":{"role":"user"},"content":{"parts":["FIRST"]}}},"a-answer":{"parent":"z-first","message":{"author":{"role":"assistant"},"content":{"parts":["SECOND"]}}},"b-third":{"parent":"a-answer","message":{"author":{"role":"user"},"content":{"parts":["THIRD"]}}}}}]`
	d, err := ParseJSON([]byte(body), "chatgpt")
	if err != nil {
		t.Fatal(err)
	}
	want := "user: FIRST\n\nassistant: SECOND\n\nuser: THIRD"
	if got := d.Observations[0].Content; got != want {
		t.Fatalf("content = %q, want %q", got, want)
	}
}

func TestParseJSONChatGPTExtractsObjectTextParts(t *testing.T) {
	body := `[{"id":"synthetic-object-parts","title":"object parts","current_node":"a","mapping":{"a":{"message":{"author":{"role":"user"},"content":{"parts":["plain part",{"text":"SYNTHETIC_OBJECT_TEXT"},{"content":{"text":"nested synthetic text"}}]}}}}}]`
	d, err := ParseJSON([]byte(body), "chatgpt")
	if err != nil {
		t.Fatal(err)
	}
	want := "user: plain part\nSYNTHETIC_OBJECT_TEXT\nnested synthetic text"
	if got := d.Observations[0].Content; got != want {
		t.Fatalf("content = %q, want %q", got, want)
	}
}

func TestParseJSONClaudeUUIDAndStableReplayIdentity(t *testing.T) {
	bodyA, _ := json.Marshal([]map[string]any{{"uuid": "uuid-a", "name": "same", "chat_messages": []map[string]any{{"sender": "human", "text": "A"}}}})
	bodyB, _ := json.Marshal([]map[string]any{{"uuid": "uuid-b", "name": "same", "chat_messages": []map[string]any{{"sender": "human", "text": "B"}}}})
	a, err := ParseJSON(bodyA, "claude:file.json")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseJSON(bodyB, "claude:file.json")
	if err != nil {
		t.Fatal(err)
	}
	if a.Observations[0].SyncID == b.Observations[0].SyncID {
		t.Fatal("different UUIDs must have different import identities")
	}
	if a.Observations[0].SessionID == b.Observations[0].SessionID {
		t.Fatal("different UUIDs must have different session identities")
	}
}

func TestParseJSONStableTimestampWithoutSourceTimestamp(t *testing.T) {
	body := []byte(`[ {"uuid":"uuid-a","name":"same","chat_messages":[{"sender":"human","text":"A"}]} ]`)
	a, err := ParseJSON(body, "claude:file.json")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseJSON(body, "claude:file.json")
	if err != nil {
		t.Fatal(err)
	}
	if a.Observations[0].CreatedAt != b.Observations[0].CreatedAt {
		t.Fatalf("created_at changed across replay: %q vs %q", a.Observations[0].CreatedAt, b.Observations[0].CreatedAt)
	}
}

func TestParseJSONReorderAndRenameReplay(t *testing.T) {
	for _, nativeIDs := range []bool{true, false} {
		t.Run(map[bool]string{true: "native_ids", false: "content_fallback"}[nativeIDs], func(t *testing.T) {
			a := map[string]any{"name": "A", "chat_messages": []map[string]any{{"sender": "human", "text": "Synthetic A"}}}
			b := map[string]any{"name": "B", "chat_messages": []map[string]any{{"sender": "human", "text": "Synthetic B"}}}
			if nativeIDs {
				a["uuid"], b["uuid"] = "a", "b"
			}
			first, _ := json.Marshal([]any{a, b})
			second, _ := json.Marshal([]any{b, a})
			d1, err := ParseJSON(first, "claude:original.json")
			if err != nil {
				t.Fatal(err)
			}
			d2, err := ParseJSON(second, "claude:renamed.json")
			if err != nil {
				t.Fatal(err)
			}
			s, err := store.New(store.Config{DataDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err := s.Import(d1); err != nil {
				t.Fatal(err)
			}
			r, err := s.Import(d2)
			if err != nil || r.ObservationsImported != 0 || r.SessionsImported != 0 {
				t.Fatalf("reordered replay = %+v, err = %v", r, err)
			}
		})
	}
}

func TestParseJSONChatGPTSelectedBranchAndInvalidGraphs(t *testing.T) {
	message := func(body string) map[string]any {
		return map[string]any{"author": map[string]any{"role": "user"}, "content": map[string]any{"parts": []string{body}}}
	}
	for _, tc := range []struct {
		name, current, want string
		parents             map[string]string
		fail                bool
	}{
		{"selected_branch", "b", "user: a\n\nuser: b", map[string]string{"a": "", "b": "a", "c": "a"}, false},
		{"single_leaf", "", "user: a\n\nuser: b", map[string]string{"a": "", "b": "a"}, false},
		{"missing_parent", "b", "", map[string]string{"b": "absent"}, true},
		{"cycle", "b", "", map[string]string{"a": "b", "b": "a"}, true},
		{"ambiguous_branch", "", "", map[string]string{"a": "", "b": "a", "c": "a"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapping := map[string]any{}
			for key, parent := range tc.parents {
				mapping[key] = map[string]any{"parent": parent, "message": message(key)}
			}
			raw, _ := json.Marshal(map[string]any{"mapping": mapping, "current_node": tc.current})
			d, err := ParseJSON(raw, "chatgpt")
			if tc.fail {
				if err == nil {
					t.Fatal("invalid graph accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := d.Observations[0].Content; got != tc.want {
				t.Fatalf("content = %q, want %q", got, tc.want)
			}
		})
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
	again, err := ParseMarkdownBatch(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.New(store.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Import(d); err != nil {
		t.Fatal(err)
	}
	if result, err := s.Import(again); err != nil || result.ObservationsImported != 0 {
		t.Fatalf("Markdown replay = %+v, err = %v", result, err)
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
