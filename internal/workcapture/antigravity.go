package workcapture

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

var (
	reAGExitCode    = regexp.MustCompile(`Command exited with code (-?\d+)\.`)
	reUserReqOpen   = regexp.MustCompile(`(?is)<USER_REQUEST>\s*`)
	reUserReqClose  = regexp.MustCompile(`(?is)\s*</USER_REQUEST>`)
	reAddlMetaBlock = regexp.MustCompile(`(?is)<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>`)
)

type agRecord struct {
	StepIndex int          `json:"step_index"`
	Type      string       `json:"type"`
	Status    string       `json:"status"`
	Content   string       `json:"content"`
	Error     string       `json:"error"`
	ToolCalls []agToolCall `json:"tool_calls"`
	// Deliberately omit thinking, media, token counts, truncated_fields.
}

type agToolCall struct {
	Name string                     `json:"name"`
	Args map[string]json.RawMessage `json:"args"`
}

func parseAntigravityTranscript(path, sessionID, title string) (*ParsedSession, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}

	ps := &ParsedSession{
		Host:        HostAntigravity,
		SessionID:   sessionID,
		SessionPath: path,
		Title:       strings.TrimSpace(title),
	}

	// If file is large (> antigravityTailBytes), read head first to extract the
	// original user goal, then seek to the bounded tail window.
	fileSize := info.Size()
	if fileSize > antigravityTailBytes {
		ps.OriginalGoal = extractAntigravityHeadGoal(f)
		ps.ParseWarnings = appendBounded(ps.ParseWarnings,
			fmt.Sprintf("tail window truncated (%.1f MiB log; parsed head + last 4 MiB)", float64(fileSize)/(1024*1024)), 4)
		if _, err := f.Seek(fileSize-antigravityTailBytes, io.SeekStart); err != nil {
			return nil, err
		}
		br := bufio.NewReaderSize(f, 64*1024)
		// Discard the partial first line after seeking.
		_, _, _ = readLineBounded(br, maxLineBytes)
		if err := streamAntigravityReader(br, ps); err != nil {
			return nil, err
		}
	} else {
		br := bufio.NewReaderSize(f, 64*1024)
		if err := streamAntigravityReader(br, ps); err != nil {
			return nil, err
		}
	}

	if ps.OriginalGoal == "" && ps.Title != "" {
		ps.OriginalGoal = ps.Title
	}
	return ps, nil
}

func extractAntigravityHeadGoal(f *os.File) string {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return ""
	}
	br := bufio.NewReaderSize(io.LimitReader(f, antigravityHeadBytes), 32*1024)
	for i := 0; i < 64; i++ {
		line, oversized, err := readLineBounded(br, maxLineBytes)
		if len(line) > 0 && !oversized && bytes.Contains(line, []byte(`"USER_INPUT"`)) {
			var rec agRecord
			if json.Unmarshal(line, &rec) == nil && rec.Type == "USER_INPUT" {
				if goal := cleanAntigravityUserText(rec.Content); goal != "" {
					return goal
				}
			}
		}
		if err != nil {
			break
		}
	}
	return ""
}

func streamAntigravityReader(br *bufio.Reader, ps *ParsedSession) error {
	var pendingCmdSeqs []int
	nextSeq := 0
	for {
		line, oversized, err := readLineBounded(br, maxLineBytes)
		if oversized {
			ps.ParseWarnings = appendBounded(ps.ParseWarnings, "skipped oversized transcript line", 4)
		} else if len(line) > 0 {
			processAntigravityLine(line, ps, &pendingCmdSeqs, &nextSeq)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
	}
	return nil
}

func processAntigravityLine(line []byte, ps *ParsedSession, pendingCmdSeqs *[]int, nextSeq *int) {
	// Fast-path discard of SYSTEM_MESSAGE and CHECKPOINT boilerplate lines.
	if bytes.Contains(line, []byte(`"type":"SYSTEM_MESSAGE"`)) || bytes.Contains(line, []byte(`"type": "SYSTEM_MESSAGE"`)) {
		return
	}
	var rec agRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return
	}

	switch rec.Type {
	case "USER_INPUT":
		text := cleanAntigravityUserText(rec.Content)
		if text == "" {
			return
		}
		ps.Telemetry.TotalSteps++
		ps.Telemetry.TotalUserTurns++
		if ps.OriginalGoal == "" {
			ps.OriginalGoal = text
		}
		*pendingCmdSeqs = nil
		ps.RecentTurns = appendBoundedTurn(ps.RecentTurns, InteractionTurn{User: text}, 2)

	case "PLANNER_RESPONSE":
		ps.Telemetry.TotalSteps++
		// Record assistant visible reply text (thinking is intentionally ignored).
		if reply := strings.TrimSpace(rec.Content); reply != "" {
			if len(ps.RecentTurns) == 0 {
				ps.RecentTurns = append(ps.RecentTurns, InteractionTurn{Assistant: reply})
			} else {
				ps.RecentTurns[len(ps.RecentTurns)-1].Assistant = reply
			}
		}
		// Reset pending command queue for this planner turn's tool batch.
		*pendingCmdSeqs = (*pendingCmdSeqs)[:0]
		for _, tc := range rec.ToolCalls {
			ps.Telemetry.TotalSteps++
			switch tc.Name {
			case "update_steps":
				if items := parseAntigravitySteps(tc.Args["steps"]); len(items) > 0 {
					ps.Checklist = items
				}
			case "manage_task":
				action := jsonRawString(tc.Args["Action"])
				taskID := jsonRawString(tc.Args["TaskId"])
				if action != "" {
					entry := "manage_task:" + action
					if taskID != "" {
						entry += "(" + clipRunes(taskID, 24) + ")"
					}
					ps.TaskActivities = appendBounded(ps.TaskActivities, entry, 4)
				}
			case "edit_file", "write_file", "multi_replace_file_content", "replace_file_content":
				p := firstNonEmptyString(
					jsonRawString(tc.Args["Path"]),
					jsonRawString(tc.Args["TargetFile"]),
					jsonRawString(tc.Args["path"]),
				)
				if p == "" {
					continue
				}
				ps.Telemetry.TotalEdits++
				recordTelemetryEdit(&ps.Telemetry, p)
				if IsSensitivePath(p) {
					ps.SkippedSensitive++
					ps.RecentFileEdits = appendBoundedFileEdit(ps.RecentFileEdits, FileChangeEvent{Tool: tc.Name, Path: redactedSensitivePath}, 8)
					continue
				}
				ps.RecentFileEdits = appendBoundedFileEdit(ps.RecentFileEdits, FileChangeEvent{Tool: tc.Name, Path: p}, 8)
			case "run_command":
				cmdLine := strings.TrimSpace(jsonRawString(tc.Args["CommandLine"]))
				summary := strings.TrimSpace(jsonRawString(tc.Args["toolSummary"]))
				if cmdLine == "" {
					continue
				}
				ps.Telemetry.TotalCommands++
				if commandTouchesSensitivePath(cmdLine) {
					ps.SkippedSensitive++
					cmdLine = "[command touching sensitive path omitted]"
				}
				*nextSeq++
				ev := CommandEvent{seq: *nextSeq, Command: cmdLine, Summary: summary}
				ps.RecentCommands = appendBoundedCommand(ps.RecentCommands, ev, 6)
				*pendingCmdSeqs = append(*pendingCmdSeqs, ev.seq)
			}
		}

	case "GENERIC":
		// Pair with earliest pending run_command if this output looks like a command result.
		if len(*pendingCmdSeqs) == 0 || rec.Content == "" {
			return
		}
		m := reAGExitCode.FindStringSubmatch(rec.Content)
		if len(m) != 2 {
			return
		}
		code, err := strconv.Atoi(m[1])
		if err != nil {
			return
		}
		seq := (*pendingCmdSeqs)[0]
		*pendingCmdSeqs = (*pendingCmdSeqs)[1:]
		cmd := findCommandBySeq(ps.RecentCommands, seq)
		if cmd == nil {
			return
		}
		cmd.ExitCode = &code
		if code == 0 {
			ps.Telemetry.ConsecutiveFailures = 0
		} else {
			cmd.IsError = true
			ps.Telemetry.TotalCommandErrors++
			ps.Telemetry.ConsecutiveFailures++
			ps.Telemetry.RecentErrorEvents++
			recordTelemetryFailingCmd(&ps.Telemetry, cmd.Command)
			if cmd.Command == "[command touching sensitive path omitted]" {
				ps.SkippedSensitive++
				cmd.ErrorText = "[output omitted: sensitive path]"
				return
			}
			errSnippet := extractAGCommandErrorTail(rec.Content, 360)
			cmd.ErrorText = errSnippet
			if errSnippet != "" {
				ps.RecentErrors = appendBounded(ps.RecentErrors, "exit "+strconv.Itoa(code)+": "+errSnippet, 4)
			}
		}

	case "ERROR_MESSAGE":
		errMsg := strings.TrimSpace(rec.Error)
		if errMsg == "" {
			errMsg = strings.TrimSpace(rec.Content)
		}
		if errMsg != "" {
			ps.Telemetry.RecentErrorEvents++
			ps.Telemetry.ConsecutiveFailures++
			ps.RecentErrors = appendBounded(ps.RecentErrors, clipRunes(errMsg, 320), 4)
		}
	}
}

func findCommandBySeq(cmds []CommandEvent, seq int) *CommandEvent {
	for i := range cmds {
		if cmds[i].seq == seq {
			return &cmds[i]
		}
	}
	return nil
}

func parseAntigravitySteps(raw json.RawMessage) []ChecklistItem {
	if len(raw) == 0 {
		return nil
	}
	var items []ChecklistItem
	// Case 1: direct JSON array [{"title":"...","status":"..."}]
	if err := json.Unmarshal(raw, &items); err == nil && len(items) > 0 {
		return normalizeChecklist(items)
	}
	// Case 2: JSON-encoded string containing the array (observed in live Antigravity logs)
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err == nil && strings.TrimSpace(encoded) != "" {
		if err := json.Unmarshal([]byte(encoded), &items); err == nil && len(items) > 0 {
			return normalizeChecklist(items)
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

func cleanAntigravityUserText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reAddlMetaBlock.ReplaceAllString(s, "")
	s = reUserReqOpen.ReplaceAllString(s, "")
	s = reUserReqClose.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func extractAGCommandErrorTail(content string, maxRunes int) string {
	idx := strings.Index(content, "Command output:")
	body := content
	if idx >= 0 {
		body = content[idx+len("Command output:"):]
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	// Keep the last non-empty lines so stack traces / failing assertions survive.
	lines := strings.Split(body, "\n")
	var kept []string
	for i := len(lines) - 1; i >= 0 && len(kept) < 8; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		kept = append(kept, l)
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	joined := strings.Join(kept, " | ")
	return tailRunes(joined, maxRunes)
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
