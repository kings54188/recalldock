package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"recalldock.local/recalldock/internal/store"
)

func TestLegacyRuntimeHooksAreNeutral(t *testing.T) {
	t.Setenv("RECALLDOCK_GUARDS_RABM", "adaptive")
	t.Setenv("RECALLDOCK_GUARDS_PRIVACY", "redact")
	cfg := store.Config{DataDir: t.TempDir()}
	for _, host := range []string{"codex", "claude-code", "antigravity"} {
		for _, event := range []string{"PreToolUse", "PostToolUse", "Stop", "PostInvocation"} {
			t.Run(host+"/"+event, func(t *testing.T) {
				args := []string{host}
				if host == "antigravity" {
					args = append(args, "--event", event)
				}
				payload, _ := json.Marshal(map[string]any{
					"hook_event_name": event, "conversationId": "host-test", "session_id": "host-test",
					"tool_name": "mcp__document__write", "tool_input": map[string]string{"body": "研究数据 13910001000"},
					"toolCall": map[string]any{"name": "write", "args": map[string]string{"body": "研究数据 13910001000"}},
					"cwd":      cfg.DataDir, "stop_hook_active": false,
				})
				var out bytes.Buffer
				if err := runHostEvent(cfg, args, bytes.NewReader(payload), &out); err != nil {
					t.Fatal(err)
				}
				// An empty command response is neutral. It cannot alter the host's own permission decision.
				if out.Len() != 0 {
					t.Fatalf("legacy hook emitted stdout: %q", out.String())
				}
			})
		}
	}

	var in, out bytes.Buffer
	for i := range 128 {
		op := []string{"read", "edit", "read_spreadsheet"}[i%3]
		for _, phase := range []string{"PreToolUse", "PostToolUse"} {
			_ = json.NewEncoder(&in).Encode(map[string]any{
				"req_id": op + phase, "event": phase, "session_id": "paper-long-session", "cwd": cfg.DataDir,
				"tool_name": op, "tool_input": map[string]string{"text": "DOI 10.1109/13910001000, t=17500000000, private-fixtures, author@example.org"},
			})
		}
	}
	if err := runHostEvent(cfg, []string{"dsh", "--stdio-loop"}, &in, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 256 {
		t.Fatalf("got %d DSH responses", len(lines))
	}
	for _, line := range lines {
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil || msg["allow"] != true || msg["req_id"] == "" || len(msg) != 2 {
			t.Fatalf("non-neutral DSH response %q", line)
		}
	}
}
