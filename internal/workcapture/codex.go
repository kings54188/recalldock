package workcapture

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

type codexRecord struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

type codexEventMsgPayload struct {
	Type string          `json:"type"`
	Item json.RawMessage `json:"item"`
}

type codexCompletedItem struct {
	Type             string          `json:"type"`
	Content          json.RawMessage `json:"content"`
	Command          json.RawMessage `json:"command"`
	ExitCode         *int            `json:"exit_code"`
	Status           string          `json:"status"`
	AggregatedOutput string          `json:"aggregated_output"`
	Changes          json.RawMessage `json:"changes"`
	Stderr           string          `json:"stderr"`
	Server           string          `json:"server"`
	Tool             string          `json:"tool"`
	Result           struct {
		IsError bool            `json:"isError"`
		Content json.RawMessage `json:"content"`
	} `json:"result"`
}

type codexResponsePayload struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Input     json.RawMessage `json:"input"`
	Output    json.RawMessage `json:"output"`
	Status    string          `json:"status"`
}

type codexFallbackState struct {
	sawStructuredCmds  bool
	sawStructuredEdits bool
	pending            map[string]codexPendingCall
	pendingOrder       []string
	nextSeq            int
	fallbackCommands   []CommandEvent
	fallbackEdits      []FileChangeEvent
	fallbackErrors     []string
	fallbackCmdCount   int
	fallbackCmdErrs    int
	fallbackEditCount  int
	fallbackConsecFail int
	fallbackEditCounts map[string]int
	fallbackFailCmds   map[string]int
}

type codexPendingCall struct {
	name      string
	cmdSeq    int
	sensitive bool
}

func parseCodexSession(path, sessionID string) (*ParsedSession, error) {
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
		Host:        HostCodex,
		SessionID:   sessionID,
		SessionPath: path,
	}

	headGoal, headSID := extractCodexHeadGoalAndID(f)
	if headGoal != "" {
		ps.OriginalGoal = headGoal
	}
	if ps.SessionID == "" && headSID != "" {
		ps.SessionID = headSID
	}

	fb := &codexFallbackState{
		pending: make(map[string]codexPendingCall, 32),
	}

	fileSize := info.Size()
	if fileSize > codexTailBytes {
		ps.ParseWarnings = appendBounded(ps.ParseWarnings,
			fmt.Sprintf("tail window truncated (%.1f MiB log; parsed head + last 4 MiB)", float64(fileSize)/(1024*1024)), 4)
		if _, err := f.Seek(fileSize-codexTailBytes, io.SeekStart); err != nil {
			return nil, err
		}
		br := bufio.NewReaderSize(f, 64*1024)
		// Discard partial first line after seeking.
		_, _, _ = readLineBounded(br, maxLineBytes)
		if err := streamCodexReader(br, ps, fb); err != nil {
			return nil, err
		}
	} else {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		br := bufio.NewReaderSize(f, 64*1024)
		if err := streamCodexReader(br, ps, fb); err != nil {
			return nil, err
		}
	}

	// Merge response_item fallback tools ONLY if structured item_completed events
	// were absent (older Codex rollouts), preventing duplicate counting.
	if !fb.sawStructuredCmds && len(fb.fallbackCommands) > 0 {
		ps.RecentCommands = fb.fallbackCommands
		ps.Telemetry.TotalCommands += fb.fallbackCmdCount
		ps.Telemetry.TotalCommandErrors += fb.fallbackCmdErrs
		if ps.Telemetry.ConsecutiveFailures == 0 {
			ps.Telemetry.ConsecutiveFailures = fb.fallbackConsecFail
		}
		for sig, cnt := range fb.fallbackFailCmds {
			for i := 0; i < cnt; i++ {
				recordTelemetryFailingCmd(&ps.Telemetry, sig)
			}
		}
		for _, e := range fb.fallbackErrors {
			ps.RecentErrors = appendBounded(ps.RecentErrors, e, 4)
			ps.Telemetry.RecentErrorEvents++
		}
	}
	if !fb.sawStructuredEdits && len(fb.fallbackEdits) > 0 {
		ps.RecentFileEdits = fb.fallbackEdits
		ps.Telemetry.TotalEdits += fb.fallbackEditCount
		for p, cnt := range fb.fallbackEditCounts {
			for i := 0; i < cnt; i++ {
				recordTelemetryEdit(&ps.Telemetry, p)
			}
		}
	}

	if ps.SessionID == "" {
		ps.SessionID = inferSessionIDFromPath(HostCodex, path)
	}
	return ps, nil
}

func extractCodexHeadGoalAndID(f *os.File) (string, string) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", ""
	}
	br := bufio.NewReaderSize(io.LimitReader(f, codexHeadBytes), 32*1024)
	var goal, sid string
	for i := 0; i < 160; i++ {
		line, oversized, err := readLineBounded(br, maxLineBytes)
		if len(line) > 0 && !oversized {
			// Line 1 session_meta gives session_id (skip decoding base_instructions).
			if i == 0 && (bytes.Contains(line, []byte(`"type":"session_meta"`)) || bytes.Contains(line, []byte(`"type": "session_meta"`))) {
				var meta struct {
					Payload struct {
						ID        string `json:"id"`
						SessionID string `json:"session_id"`
					} `json:"payload"`
				}
				if json.Unmarshal(line, &meta) == nil {
					sid = firstNonEmptyString(meta.Payload.SessionID, meta.Payload.ID)
				}
			} else if goal == "" && !shouldFastSkipCodexLine(line) {
				var rec codexRecord
				if json.Unmarshal(line, &rec) == nil {
					switch rec.Type {
					case "event_msg":
						var ev codexEventMsgPayload
						if json.Unmarshal(rec.Payload, &ev) == nil && ev.Type == "item_completed" {
							var it codexCompletedItem
							if json.Unmarshal(ev.Item, &it) == nil && it.Type == "UserMessage" {
								if txt := extractCodexContentText(it.Content); txt != "" {
									goal = txt
								}
							}
						}
					case "response_item":
						var rp codexResponsePayload
						if json.Unmarshal(rec.Payload, &rp) == nil && rp.Type == "message" && rp.Role == "user" {
							if txt := extractCodexContentText(rp.Content); txt != "" {
								goal = txt
							}
						}
					}
				}
			}
			if goal != "" && sid != "" {
				return goal, sid
			}
		}
		if err != nil {
			break
		}
	}
	return goal, sid
}

func streamCodexReader(br *bufio.Reader, ps *ParsedSession, fb *codexFallbackState) error {
	for {
		line, oversized, err := readLineBounded(br, maxLineBytes)
		if oversized {
			ps.ParseWarnings = appendBounded(ps.ParseWarnings, "skipped oversized codex log line", 4)
		} else if len(line) > 0 {
			processCodexLine(line, ps, fb)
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

var codexSkipMarkers = [][]byte{
	[]byte(`"type":"token_usage_record"`),
	[]byte(`"type": "token_usage_record"`),
	[]byte(`"type":"world_state"`),
	[]byte(`"type": "world_state"`),
	[]byte(`"type":"turn_context"`),
	[]byte(`"type": "turn_context"`),
	[]byte(`"type":"session_meta"`),
	[]byte(`"type": "session_meta"`),
	[]byte(`"type":"token_count"`),
	[]byte(`"type": "token_count"`),
	[]byte(`"type":"thread_settings_applied"`),
	[]byte(`"type": "thread_settings_applied"`),
	[]byte(`"type":"task_started"`),
	[]byte(`"type": "task_started"`),
	[]byte(`"type":"task_complete"`),
	[]byte(`"type": "task_complete"`),
	[]byte(`"type":"reasoning"`),
	[]byte(`"type": "reasoning"`),
	[]byte(`"type":"Reasoning"`),
	[]byte(`"type": "Reasoning"`),
	[]byte(`"role":"developer"`),
	[]byte(`"role": "developer"`),
}

func shouldFastSkipCodexLine(line []byte) bool {
	for _, m := range codexSkipMarkers {
		if bytes.Contains(line, m) {
			return true
		}
	}
	if !bytes.Contains(line, []byte(`"event_msg"`)) && !bytes.Contains(line, []byte(`"response_item"`)) {
		return true
	}
	return false
}

func processCodexLine(line []byte, ps *ParsedSession, fb *codexFallbackState) {
	if shouldFastSkipCodexLine(line) {
		return
	}
	var rec codexRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return
	}
	switch rec.Type {
	case "event_msg":
		var ev codexEventMsgPayload
		if json.Unmarshal(rec.Payload, &ev) != nil || ev.Type != "item_completed" {
			return
		}
		var it codexCompletedItem
		if json.Unmarshal(ev.Item, &it) != nil {
			return
		}
		processCodexCompletedItem(it, ps, fb)
	case "response_item":
		var rp codexResponsePayload
		if json.Unmarshal(rec.Payload, &rp) != nil {
			return
		}
		processCodexResponseItem(rp, ps, fb)
	}
}

func processCodexCompletedItem(it codexCompletedItem, ps *ParsedSession, fb *codexFallbackState) {
	switch it.Type {
	case "UserMessage":
		txt := extractCodexContentText(it.Content)
		if txt == "" {
			return
		}
		recordCodexUserTurn(ps, txt)
	case "AgentMessage":
		txt := extractCodexContentText(it.Content)
		if txt == "" {
			return
		}
		recordCodexAssistantReply(ps, txt)
	case "CommandExecution":
		fb.sawStructuredCmds = true
		cmdLine := extractCodexCommandString(it.Command)
		if cmdLine == "" {
			return
		}
		ps.Telemetry.TotalSteps++
		ps.Telemetry.TotalCommands++
		sensitive := commandTouchesSensitivePath(cmdLine)
		if sensitive {
			ps.SkippedSensitive++
			cmdLine = "[command touching sensitive path omitted]"
		}
		ev := CommandEvent{Command: cmdLine, ExitCode: it.ExitCode}
		isErr := strings.EqualFold(it.Status, "failed") || strings.EqualFold(it.Status, "error")
		if it.ExitCode != nil && *it.ExitCode != 0 {
			isErr = true
		}
		if isErr {
			ev.IsError = true
			ps.Telemetry.TotalCommandErrors++
			ps.Telemetry.ConsecutiveFailures++
			ps.Telemetry.RecentErrorEvents++
			recordTelemetryFailingCmd(&ps.Telemetry, cmdLine)
			if sensitive {
				ps.SkippedSensitive++
				ev.ErrorText = "[output omitted: sensitive path]"
			} else {
				errTxt := extractClaudeErrorTail(it.AggregatedOutput, 320)
				ev.ErrorText = errTxt
				if errTxt != "" {
					prefix := "codex command error: "
					if it.ExitCode != nil {
						prefix = "exit " + strconv.Itoa(*it.ExitCode) + ": "
					}
					ps.RecentErrors = appendBounded(ps.RecentErrors, prefix+errTxt, 4)
				}
			}
		} else {
			ps.Telemetry.ConsecutiveFailures = 0
		}
		ps.RecentCommands = appendBoundedCommand(ps.RecentCommands, ev, 6)
	case "FileChange":
		fb.sawStructuredEdits = true
		paths := extractCodexFileChangePaths(it.Changes)
		for _, p := range paths {
			ps.Telemetry.TotalSteps++
			ps.Telemetry.TotalEdits++
			recordTelemetryEdit(&ps.Telemetry, p)
			if IsSensitivePath(p) {
				ps.SkippedSensitive++
				ps.RecentFileEdits = appendBoundedFileEdit(ps.RecentFileEdits, FileChangeEvent{Tool: "FileChange", Path: redactedSensitivePath}, 8)
			} else {
				ps.RecentFileEdits = appendBoundedFileEdit(ps.RecentFileEdits, FileChangeEvent{Tool: "FileChange", Path: p}, 8)
			}
		}
		if strings.EqualFold(it.Status, "failed") || strings.TrimSpace(it.Stderr) != "" {
			ps.Telemetry.RecentErrorEvents++
			ps.Telemetry.ConsecutiveFailures++
			if errTxt := extractClaudeErrorTail(it.Stderr, 280); errTxt != "" {
				ps.RecentErrors = appendBounded(ps.RecentErrors, "file change error: "+errTxt, 4)
			}
		}
	case "McpToolCall":
		ps.Telemetry.TotalSteps++
		if it.Result.IsError || strings.EqualFold(it.Status, "failed") {
			ps.Telemetry.RecentErrorEvents++
			ps.Telemetry.ConsecutiveFailures++
			errTxt := extractClaudeErrorTail(extractCodexContentText(it.Result.Content), 280)
			if errTxt == "" {
				errTxt = "status=" + nonEmptyOr(it.Status, "error")
			}
			label := firstNonEmptyString(it.Tool, it.Server, "mcp")
			ps.RecentErrors = appendBounded(ps.RecentErrors, label+" error: "+errTxt, 4)
		}
	}
}

func processCodexResponseItem(rp codexResponsePayload, ps *ParsedSession, fb *codexFallbackState) {
	switch rp.Type {
	case "message":
		switch rp.Role {
		case "user":
			if txt := extractCodexContentText(rp.Content); txt != "" {
				recordCodexUserTurn(ps, txt)
			}
		case "assistant":
			if txt := extractCodexContentText(rp.Content); txt != "" {
				recordCodexAssistantReply(ps, txt)
			}
		}
	case "function_call", "custom_tool_call":
		if fb.sawStructuredCmds && fb.sawStructuredEdits {
			return
		}
		name := strings.ToLower(strings.TrimSpace(rp.Name))
		rawArgs := rp.Arguments
		if len(rawArgs) == 0 {
			rawArgs = rp.Input
		}
		switch name {
		case "exec", "shell", "shell_command", "exec_command", "local_shell":
			cmdLine := extractCodexFallbackCommand(rawArgs)
			if cmdLine == "" {
				return
			}
			fb.fallbackCmdCount++
			sensitive := commandTouchesSensitivePath(cmdLine)
			if sensitive {
				cmdLine = "[command touching sensitive path omitted]"
			}
			fb.nextSeq++
			ev := CommandEvent{seq: fb.nextSeq, Command: cmdLine}
			fb.fallbackCommands = appendBoundedCommand(fb.fallbackCommands, ev, 6)
			if rp.CallID != "" {
				trackCodexPending(fb, rp.CallID, codexPendingCall{name: name, cmdSeq: ev.seq, sensitive: sensitive})
			}
		case "apply_patch", "edit_file", "write_file":
			for _, p := range extractCodexPatchPaths(rawArgs) {
				fb.fallbackEditCount++
				if fb.fallbackEditCounts == nil {
					fb.fallbackEditCounts = make(map[string]int, 8)
				}
				fb.fallbackEditCounts[p]++
				if IsSensitivePath(p) {
					fb.fallbackEdits = appendBoundedFileEdit(fb.fallbackEdits, FileChangeEvent{Tool: rp.Name, Path: redactedSensitivePath}, 8)
				} else {
					fb.fallbackEdits = appendBoundedFileEdit(fb.fallbackEdits, FileChangeEvent{Tool: rp.Name, Path: p}, 8)
				}
			}
		}
	case "function_call_output", "custom_tool_call_output":
		if fb.sawStructuredCmds || rp.CallID == "" {
			return
		}
		pcall, ok := fb.pending[rp.CallID]
		if !ok {
			return
		}
		delete(fb.pending, rp.CallID)
		outStr := extractCodexOutputText(rp.Output)
		if pcall.cmdSeq <= 0 {
			return
		}
		cmd := findCommandBySeq(fb.fallbackCommands, pcall.cmdSeq)
		if cmd == nil {
			return
		}
		if m := reDSHExitCode.FindStringSubmatch(outStr); len(m) == 2 {
			if code, err := strconv.Atoi(m[1]); err == nil {
				cmd.ExitCode = &code
				if code != 0 {
					cmd.IsError = true
					fb.fallbackCmdErrs++
					fb.fallbackConsecFail++
					if fb.fallbackFailCmds == nil {
						fb.fallbackFailCmds = make(map[string]int, 8)
					}
					fb.fallbackFailCmds[cmd.Command]++
					if pcall.sensitive {
						cmd.ErrorText = "[output omitted: sensitive path]"
					} else if errTxt := extractClaudeErrorTail(outStr, 300); errTxt != "" {
						cmd.ErrorText = errTxt
						fb.fallbackErrors = appendBounded(fb.fallbackErrors, "exit "+strconv.Itoa(code)+": "+errTxt, 4)
					}
				} else {
					fb.fallbackConsecFail = 0
				}
			}
		}
	}
}

func trackCodexPending(fb *codexFallbackState, id string, call codexPendingCall) {
	if len(fb.pendingOrder) >= 64 {
		oldest := fb.pendingOrder[0]
		fb.pendingOrder = fb.pendingOrder[1:]
		delete(fb.pending, oldest)
	}
	fb.pending[id] = call
	fb.pendingOrder = append(fb.pendingOrder, id)
}

func recordCodexUserTurn(ps *ParsedSession, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	// Deduplicate when Codex logs both response_item(role=user) and item_completed(UserMessage).
	if len(ps.RecentTurns) > 0 && strings.TrimSpace(ps.RecentTurns[len(ps.RecentTurns)-1].User) == text {
		return
	}
	ps.Telemetry.TotalSteps++
	ps.Telemetry.TotalUserTurns++
	if ps.OriginalGoal == "" {
		ps.OriginalGoal = text
	}
	ps.RecentTurns = appendBoundedTurn(ps.RecentTurns, InteractionTurn{User: text}, 2)
}

func recordCodexAssistantReply(ps *ParsedSession, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if len(ps.RecentTurns) > 0 && strings.TrimSpace(ps.RecentTurns[len(ps.RecentTurns)-1].Assistant) == text {
		return
	}
	ps.Telemetry.TotalSteps++
	if len(ps.RecentTurns) == 0 {
		ps.RecentTurns = append(ps.RecentTurns, InteractionTurn{Assistant: text})
	} else {
		ps.RecentTurns[len(ps.RecentTurns)-1].Assistant = text
	}
}

func extractCodexContentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, strings.TrimSpace(b.Text))
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	}
	return ""
}

func extractCodexCommandString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return strings.TrimSpace(s)
		}
	}
	if trimmed[0] == '[' {
		var argv []string
		if json.Unmarshal(trimmed, &argv) == nil && len(argv) > 0 {
			return strings.TrimSpace(strings.Join(argv, " "))
		}
	}
	return ""
}

func extractCodexFileChangePaths(raw json.RawMessage) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '[' {
		var arr []struct {
			Path     string `json:"path"`
			FilePath string `json:"file_path"`
		}
		if json.Unmarshal(trimmed, &arr) == nil {
			var out []string
			for _, it := range arr {
				if p := firstNonEmptyString(it.Path, it.FilePath); p != "" {
					out = append(out, p)
				}
			}
			return out
		}
	}
	if trimmed[0] == '{' {
		var obj map[string]json.RawMessage
		if json.Unmarshal(trimmed, &obj) == nil {
			var out []string
			for k := range obj {
				if strings.TrimSpace(k) != "" {
					out = append(out, strings.TrimSpace(k))
				}
			}
			return out
		}
	}
	return nil
}

func extractCodexFallbackCommand(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	// Arguments may be a JSON-encoded string containing JSON or a direct object/string.
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return ""
		}
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "{") {
			trimmed = []byte(s)
		} else {
			return s
		}
	}
	var obj struct {
		Command json.RawMessage `json:"command"`
		Cmd     string          `json:"cmd"`
	}
	if json.Unmarshal(trimmed, &obj) == nil {
		if c := extractCodexCommandString(obj.Command); c != "" {
			return c
		}
		if strings.TrimSpace(obj.Cmd) != "" {
			return strings.TrimSpace(obj.Cmd)
		}
	}
	return ""
}

func extractCodexPatchPaths(raw json.RawMessage) []string {
	s := extractCodexOutputText(raw)
	if s == "" {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		for _, prefix := range []string{"*** Update File:", "*** Add File:", "*** Delete File:"} {
			if strings.HasPrefix(line, prefix) {
				p := strings.TrimSpace(strings.TrimPrefix(line, prefix))
				if p != "" && !seen[p] {
					seen[p] = true
					out = append(out, p)
				}
			}
		}
	}
	return out
}

func extractCodexOutputText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s
		}
	}
	return string(trimmed)
}
