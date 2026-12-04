package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
)

const maxHookPayloadBytes = 256 * 1024

func isLegacyGuardEvent(name string) bool {
	switch name {
	case "PreToolUse", "PostToolUse", "PostToolUseFailure", "PostInvocation",
		"Stop", "PreCompact", "PostCompact", "CompactionEnd", "UserPromptSubmit":
		return true
	default:
		return false
	}
}

// Retired runtime hooks acknowledge successfully with no host directive. The
// lifecycle handler still owns SessionStart, SessionEnd, and SubagentStart.
func maybeAcknowledgeLegacyGuardHook(args []string, in io.Reader, out io.Writer) (bool, io.Reader, error) {
	if len(args) == 0 {
		return false, in, nil
	}
	host := args[0]
	if host == "dsh" && len(args) == 2 && args[1] == "--stdio-loop" {
		return true, nil, acknowledgeLegacyDSHBridge(in, out)
	}
	if host != "antigravity" && host != "claude-code" && host != "codex" {
		return false, in, nil
	}
	options, err := parseCLIOptions(args[1:], []string{"--event"}, []string{"--auto-project"})
	if err != nil {
		return false, in, nil
	}
	if event := options.Values["--event"]; event != "" {
		return isLegacyGuardEvent(event), in, nil
	}
	if host == "antigravity" {
		return false, in, nil
	}

	raw, err := io.ReadAll(io.LimitReader(in, maxHookPayloadBytes+1))
	if err != nil {
		return true, nil, err
	}
	var header struct {
		Event string `json:"hook_event_name"`
	}
	switch {
	case len(raw) > maxHookPayloadBytes:
		// The lifecycle handler already rejects events above its own much
		// smaller limit. Oversized stale tool hooks can safely exit quietly.
		return true, nil, nil
	case json.Unmarshal(raw, &header) == nil && isLegacyGuardEvent(header.Event):
		return true, nil, nil
	default:
		return false, bytes.NewReader(raw), nil
	}
}

// Old installed Cordis copies can start the bridge during an upgrade. The
// bridge accepts their correlation ID and emits no fields that turn into
// model messages or tool decisions.
func acknowledgeLegacyDSHBridge(in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), maxHookPayloadBytes)
	enc := json.NewEncoder(out)
	for scanner.Scan() {
		var req struct {
			ID string `json:"req_id"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil || req.ID == "" {
			continue
		}
		if err := enc.Encode(struct {
			ID    string `json:"req_id"`
			Allow bool   `json:"allow"`
		}{req.ID, true}); err != nil {
			return err
		}
	}
	return scanner.Err()
}
