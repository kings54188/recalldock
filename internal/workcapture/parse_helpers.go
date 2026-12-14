package workcapture

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

func findCommandBySeq(cmds []CommandEvent, seq int) *CommandEvent {
	for i := range cmds {
		if cmds[i].seq == seq {
			return &cmds[i]
		}
	}
	return nil
}

func normalizeChecklist(in []ChecklistItem) []ChecklistItem {
	out := make([]ChecklistItem, 0, len(in))
	for _, it := range in {
		title := strings.TrimSpace(it.Title)
		if title == "" {
			continue
		}
		status := strings.TrimSpace(it.Status)
		if status == "" {
			status = "pending"
		}
		out = append(out, ChecklistItem{Title: title, Status: status})
	}
	return out
}

func readLineBounded(br *bufio.Reader, limit int) ([]byte, bool, error) {
	var buf []byte
	oversized := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !oversized {
			if len(buf)+len(chunk) > limit {
				oversized = true
				buf = nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if oversized {
			return nil, true, err
		}
		return bytes.TrimSpace(buf), false, err
	}
}

func jsonRawString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		// Real Antigravity transcripts often store tool_call arg values as
		// JSON-encoded strings (e.g. "\"ls -la\""). Unwrap one level safely.
		if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
			var inner string
			if json.Unmarshal([]byte(s), &inner) == nil {
				return inner
			}
		}
		return s
	}
	return ""
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func appendBounded(slice []string, item string, limit int) []string {
	if len(slice) >= limit {
		slice = append(slice[:0], slice[len(slice)-limit+1:]...)
	}
	return append(slice, item)
}

func appendBoundedFileEdit(slice []FileChangeEvent, ev FileChangeEvent, limit int) []FileChangeEvent {
	// Deduplicate adjacent identical file edits to preserve signal.
	if len(slice) > 0 && slice[len(slice)-1].Path == ev.Path {
		slice[len(slice)-1].Tool = ev.Tool
		return slice
	}
	if len(slice) >= limit {
		slice = append(slice[:0], slice[len(slice)-limit+1:]...)
	}
	return append(slice, ev)
}

func appendBoundedCommand(slice []CommandEvent, ev CommandEvent, limit int) []CommandEvent {
	if len(slice) >= limit {
		slice = append(slice[:0], slice[len(slice)-limit+1:]...)
	}
	return append(slice, ev)
}

func appendBoundedTurn(slice []InteractionTurn, turn InteractionTurn, limit int) []InteractionTurn {
	if len(slice) >= limit {
		slice = append(slice[:0], slice[len(slice)-limit+1:]...)
	}
	return append(slice, turn)
}
