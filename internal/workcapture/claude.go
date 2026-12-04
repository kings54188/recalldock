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

type claudeRecord struct {
	Type          string          `json:"type"`
	SessionID     string          `json:"sessionId"`
	IsMeta        bool            `json:"isMeta"`
	IsSidechain   bool            `json:"isSidechain"`
	Message       claudeMessage   `json:"message"`
	ToolUseResult json.RawMessage `json:"toolUseResult"`
}

type claudeMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type claudeContentBlock struct {
	Type      string                     `json:"type"`
	Text      string                     `json:"text"`
	ID        string                     `json:"id"`
	Name      string                     `json:"name"`
	Input     map[string]json.RawMessage `json:"input"`
	ToolUseID string                     `json:"tool_use_id"`
	IsError   bool                       `json:"is_error"`
	Content   json.RawMessage            `json:"content"`
	// Deliberately omit `thinking` and `signature` fields.
}

type claudeToolUseResult struct {
	Stderr                   string `json:"stderr"`
	Stdout                   string `json:"stdout"`
	Interrupted              bool   `json:"interrupted"`
	ReturnCodeInterpretation string `json:"returnCodeInterpretation"`
	FilePath                 string `json:"filePath"`
}

type claudePendingCall struct {
	name      string
	cmdSeq    int
	sensitive bool
}

func parseClaudeSession(path, sessionID string) (*ParsedSession, error) {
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
		Host:        HostClaudeCode,
		SessionID:   sessionID,
		SessionPath: path,
	}

	fileSize := info.Size()
	if fileSize > claudeTailBytes {
		headGoal, headSID := extractClaudeHeadGoalAndID(f)
		if headGoal != "" {
			ps.OriginalGoal = headGoal
		}
		if ps.SessionID == "" && headSID != "" {
			ps.SessionID = headSID
		}
		ps.ParseWarnings = appendBounded(ps.ParseWarnings,
			fmt.Sprintf("tail window truncated (%.1f MiB log; parsed head + last 4 MiB)", float64(fileSize)/(1024*1024)), 4)
		if _, err := f.Seek(fileSize-claudeTailBytes, io.SeekStart); err != nil {
			return nil, err
		}
		br := bufio.NewReaderSize(f, 64*1024)
		// Discard partial first line after seeking.
		_, _, _ = readLineBounded(br, maxLineBytes)
		if err := streamClaudeReader(br, ps); err != nil {
			return nil, err
		}
	} else {
		br := bufio.NewReaderSize(f, 64*1024)
		if err := streamClaudeReader(br, ps); err != nil {
			return nil, err
		}
	}

	if ps.SessionID == "" {
		ps.SessionID = inferSessionIDFromPath(HostClaudeCode, path)
	}
	return ps, nil
}

func extractClaudeHeadGoalAndID(f *os.File) (string, string) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", ""
	}
	br := bufio.NewReaderSize(io.LimitReader(f, claudeHeadBytes), 32*1024)
	var goal, sid string
	for i := 0; i < 128; i++ {
		line, oversized, err := readLineBounded(br, maxLineBytes)
		if len(line) > 0 && !oversized && !shouldFastSkipClaudeLine(line) {
			var rec claudeRecord
			if json.Unmarshal(line, &rec) == nil {
				if sid == "" && strings.TrimSpace(rec.SessionID) != "" {
					sid = strings.TrimSpace(rec.SessionID)
				}
				if goal == "" && rec.Type == "user" && !rec.IsMeta && !rec.IsSidechain {
					if txt, hasToolResult := extractClaudeUserPrompt(rec.Message.Content); txt != "" && !hasToolResult {
						goal = txt
					}
				}
				if goal != "" && sid != "" {
					return goal, sid
				}
			}
		}
		if err != nil {
			break
		}
	}
	return goal, sid
}

func streamClaudeReader(br *bufio.Reader, ps *ParsedSession) error {
	pending := make(map[string]claudePendingCall, 32)
	pendingOrder := make([]string, 0, 32)
	nextSeq := 0
	for {
		line, oversized, err := readLineBounded(br, maxLineBytes)
		if oversized {
			ps.ParseWarnings = appendBounded(ps.ParseWarnings, "skipped oversized claude-code log line", 4)
		} else if len(line) > 0 {
			processClaudeLine(line, ps, pending, &pendingOrder, &nextSeq)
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

var claudeSkipMarkers = [][]byte{
	[]byte(`"type":"api-request`),
	[]byte(`"type": "api-request`),
	[]byte(`"type":"file-history`),
	[]byte(`"type": "file-history`),
	[]byte(`"type":"attachment"`),
	[]byte(`"type": "attachment"`),
	[]byte(`"type":"cost-state"`),
	[]byte(`"type": "cost-state"`),
	[]byte(`"type":"system"`),
	[]byte(`"type": "system"`),
	[]byte(`"type":"queue-operation"`),
	[]byte(`"type": "queue-operation"`),
	[]byte(`"type":"last-prompt"`),
	[]byte(`"type": "last-prompt"`),
	[]byte(`"type":"permission-mode"`),
	[]byte(`"type": "permission-mode"`),
	[]byte(`"type":"atis-latch"`),
	[]byte(`"type": "atis-latch"`),
	[]byte(`"type":"mode"`),
	[]byte(`"type": "mode"`),
	[]byte(`"type":"tools-used"`),
	[]byte(`"type": "tools-used"`),
	[]byte(`"isSidechain":true`),
	[]byte(`"isSidechain": true`),
	[]byte(`"isMeta":true`),
	[]byte(`"isMeta": true`),
}

func shouldFastSkipClaudeLine(line []byte) bool {
	for _, m := range claudeSkipMarkers {
		if bytes.Contains(line, m) {
			return true
		}
	}
	if !bytes.Contains(line, []byte(`"user"`)) && !bytes.Contains(line, []byte(`"assistant"`)) {
		return true
	}
	return false
}

func processClaudeLine(line []byte, ps *ParsedSession, pending map[string]claudePendingCall, pendingOrder *[]string, nextSeq *int) {
	if shouldFastSkipClaudeLine(line) {
		return
	}
	var rec claudeRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return
	}
	if rec.IsMeta || rec.IsSidechain {
		return
	}
	if ps.SessionID == "" && strings.TrimSpace(rec.SessionID) != "" {
		ps.SessionID = strings.TrimSpace(rec.SessionID)
	}

	switch rec.Type {
	case "user":
		processClaudeUserRecord(rec, ps, pending)
	case "assistant":
		processClaudeAssistantRecord(rec, ps, pending, pendingOrder, nextSeq)
	}
}

func processClaudeUserRecord(rec claudeRecord, ps *ParsedSession, pending map[string]claudePendingCall) {
	raw := bytes.TrimSpace(rec.Message.Content)
	if len(raw) == 0 {
		return
	}
	// Case 1: plain string prompt
	if raw[0] == '"' {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			text = strings.TrimSpace(text)
			if text != "" {
				ps.Telemetry.TotalSteps++
				ps.Telemetry.TotalUserTurns++
				if ps.OriginalGoal == "" {
					ps.OriginalGoal = text
				}
				ps.RecentTurns = appendBoundedTurn(ps.RecentTurns, InteractionTurn{User: text}, 2)
			}
		}
		return
	}

	// Case 2: block array (either human text or tool_result responses)
	var blocks []claudeContentBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return
	}

	var toolMeta claudeToolUseResult
	if len(rec.ToolUseResult) > 0 && bytes.HasPrefix(bytes.TrimSpace(rec.ToolUseResult), []byte("{")) {
		_ = json.Unmarshal(rec.ToolUseResult, &toolMeta)
	}

	var textParts []string
	hasToolResult := false
	for _, blk := range blocks {
		switch blk.Type {
		case "text":
			if t := strings.TrimSpace(blk.Text); t != "" {
				textParts = append(textParts, t)
			}
		case "tool_result":
			hasToolResult = true
			processClaudeToolResult(blk, toolMeta, ps, pending)
		}
	}

	if !hasToolResult && len(textParts) > 0 {
		text := strings.TrimSpace(strings.Join(textParts, "\n"))
		if text != "" {
			ps.Telemetry.TotalSteps++
			ps.Telemetry.TotalUserTurns++
			if ps.OriginalGoal == "" {
				ps.OriginalGoal = text
			}
			ps.RecentTurns = appendBoundedTurn(ps.RecentTurns, InteractionTurn{User: text}, 2)
		}
	}
}

func processClaudeToolResult(blk claudeContentBlock, meta claudeToolUseResult, ps *ParsedSession, pending map[string]claudePendingCall) {
	pcall, hasPending := pending[blk.ToolUseID]
	if hasPending {
		delete(pending, blk.ToolUseID)
	}

	body := extractClaudeBlockContentText(blk.Content)
	if body == "" {
		body = firstNonEmptyString(meta.Stderr, meta.Stdout)
	}

	isErr := blk.IsError || meta.Interrupted
	var exitCode *int
	if m := reDSHExitCode.FindStringSubmatch(body); len(m) == 2 {
		if code, err := strconv.Atoi(m[1]); err == nil {
			exitCode = &code
			if code != 0 {
				isErr = true
			}
		}
	}
	if exitCode == nil && meta.ReturnCodeInterpretation != "" {
		lower := strings.ToLower(meta.ReturnCodeInterpretation)
		if strings.Contains(lower, "error") || strings.Contains(lower, "fail") || strings.Contains(lower, "non-zero") {
			isErr = true
		}
	}

	if hasPending && pcall.cmdSeq > 0 {
		cmd := findCommandBySeq(ps.RecentCommands, pcall.cmdSeq)
		if cmd != nil {
			if exitCode != nil {
				cmd.ExitCode = exitCode
			} else if !isErr {
				zero := 0
				cmd.ExitCode = &zero
			}
			if isErr {
				cmd.IsError = true
				ps.Telemetry.TotalCommandErrors++
				ps.Telemetry.ConsecutiveFailures++
				ps.Telemetry.RecentErrorEvents++
				recordTelemetryFailingCmd(&ps.Telemetry, cmd.Command)
				if pcall.sensitive {
					ps.SkippedSensitive++
					cmd.ErrorText = "[output omitted: sensitive path]"
				} else {
					errText := extractClaudeErrorTail(firstNonEmptyString(meta.Stderr, body), 320)
					cmd.ErrorText = errText
					if errText != "" {
						prefix := "claude bash error: "
						if exitCode != nil {
							prefix = "exit " + strconv.Itoa(*exitCode) + ": "
						}
						ps.RecentErrors = appendBounded(ps.RecentErrors, prefix+errText, 4)
					}
				}
			} else {
				ps.Telemetry.ConsecutiveFailures = 0
			}
		}
		return
	}

	if isErr {
		ps.Telemetry.RecentErrorEvents++
		ps.Telemetry.ConsecutiveFailures++
		if hasPending && pcall.sensitive {
			ps.SkippedSensitive++
			ps.RecentErrors = appendBounded(ps.RecentErrors, "[tool error omitted: sensitive path]", 4)
			return
		}
		errText := extractClaudeErrorTail(firstNonEmptyString(meta.Stderr, body), 320)
		if errText != "" {
			tag := "tool error"
			if hasPending && pcall.name != "" {
				tag = pcall.name + " error"
			}
			ps.RecentErrors = appendBounded(ps.RecentErrors, tag+": "+errText, 4)
		}
	}
}

func processClaudeAssistantRecord(rec claudeRecord, ps *ParsedSession, pending map[string]claudePendingCall, pendingOrder *[]string, nextSeq *int) {
	raw := bytes.TrimSpace(rec.Message.Content)
	if len(raw) == 0 || raw[0] != '[' {
		return
	}
	var blocks []claudeContentBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return
	}

	var replyParts []string
	hadToolUse := false
	for _, blk := range blocks {
		switch blk.Type {
		case "text":
			if t := strings.TrimSpace(blk.Text); t != "" {
				replyParts = append(replyParts, t)
			}
		case "tool_use":
			hadToolUse = true
			ps.Telemetry.TotalSteps++
			processClaudeToolUse(blk, ps, pending, pendingOrder, nextSeq)
		}
	}

	if len(replyParts) > 0 {
		ps.Telemetry.TotalSteps++
		reply := strings.TrimSpace(strings.Join(replyParts, "\n"))
		if len(ps.RecentTurns) == 0 {
			ps.RecentTurns = append(ps.RecentTurns, InteractionTurn{Assistant: reply})
		} else {
			ps.RecentTurns[len(ps.RecentTurns)-1].Assistant = reply
		}
	} else if !hadToolUse {
		// Pure thinking block; do not advance steps or pollute reply.
		return
	}
}

func processClaudeToolUse(blk claudeContentBlock, ps *ParsedSession, pending map[string]claudePendingCall, pendingOrder *[]string, nextSeq *int) {
	name := strings.TrimSpace(blk.Name)
	lower := strings.ToLower(name)
	switch lower {
	case "todowrite":
		if items := parseClaudeTodoItems(blk.Input["todos"]); len(items) > 0 {
			ps.Checklist = items
		}
	case "edit", "write", "multiedit", "notebookedit":
		p := firstNonEmptyString(
			jsonRawString(blk.Input["file_path"]),
			jsonRawString(blk.Input["notebook_path"]),
			jsonRawString(blk.Input["path"]),
		)
		if p == "" {
			return
		}
		ps.Telemetry.TotalEdits++
		recordTelemetryEdit(&ps.Telemetry, p)
		sensitive := IsSensitivePath(p)
		if sensitive {
			ps.SkippedSensitive++
			ps.RecentFileEdits = appendBoundedFileEdit(ps.RecentFileEdits, FileChangeEvent{Tool: name, Path: redactedSensitivePath}, 8)
		} else {
			ps.RecentFileEdits = appendBoundedFileEdit(ps.RecentFileEdits, FileChangeEvent{Tool: name, Path: p}, 8)
		}
		if blk.ID != "" {
			trackClaudePending(pending, pendingOrder, blk.ID, claudePendingCall{name: name, sensitive: sensitive})
		}
	case "bash":
		cmdLine := strings.TrimSpace(jsonRawString(blk.Input["command"]))
		desc := strings.TrimSpace(jsonRawString(blk.Input["description"]))
		if cmdLine == "" {
			return
		}
		ps.Telemetry.TotalCommands++
		sensitive := commandTouchesSensitivePath(cmdLine)
		if sensitive {
			ps.SkippedSensitive++
			cmdLine = "[command touching sensitive path omitted]"
		}
		*nextSeq++
		ev := CommandEvent{seq: *nextSeq, Command: cmdLine, Summary: desc}
		ps.RecentCommands = appendBoundedCommand(ps.RecentCommands, ev, 6)
		if blk.ID != "" {
			trackClaudePending(pending, pendingOrder, blk.ID, claudePendingCall{name: name, cmdSeq: ev.seq, sensitive: sensitive})
		}
	default:
		if blk.ID != "" {
			p := firstNonEmptyString(jsonRawString(blk.Input["file_path"]), jsonRawString(blk.Input["path"]))
			trackClaudePending(pending, pendingOrder, blk.ID, claudePendingCall{name: name, sensitive: IsSensitivePath(p)})
		}
	}
}

func trackClaudePending(pending map[string]claudePendingCall, order *[]string, id string, call claudePendingCall) {
	if len(*order) >= 64 {
		oldest := (*order)[0]
		*order = (*order)[1:]
		delete(pending, oldest)
	}
	pending[id] = call
	*order = append(*order, id)
}

func parseClaudeTodoItems(raw json.RawMessage) []ChecklistItem {
	if len(raw) == 0 {
		return nil
	}
	var todos []struct {
		Content string `json:"content"`
		Title   string `json:"title"`
		Status  string `json:"status"`
	}
	if json.Unmarshal(raw, &todos) != nil || len(todos) == 0 {
		return nil
	}
	items := make([]ChecklistItem, 0, len(todos))
	for _, t := range todos {
		title := firstNonEmptyString(t.Content, t.Title)
		if title != "" {
			items = append(items, ChecklistItem{Title: title, Status: t.Status})
		}
	}
	return normalizeChecklist(items)
}

func extractClaudeUserPrompt(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return strings.TrimSpace(s), false
		}
		return "", false
	}
	var blocks []claudeContentBlock
	if json.Unmarshal(trimmed, &blocks) != nil {
		return "", false
	}
	var parts []string
	hasToolResult := false
	for _, b := range blocks {
		if b.Type == "tool_result" {
			hasToolResult = true
		} else if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, strings.TrimSpace(b.Text))
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n")), hasToolResult
}

func extractClaudeBlockContentText(raw json.RawMessage) string {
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

func extractClaudeErrorTail(body string, maxRunes int) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	lines := strings.Split(body, "\n")
	var kept []string
	for i := len(lines) - 1; i >= 0 && len(kept) < 6; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		kept = append(kept, l)
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return tailRunes(strings.Join(kept, " | "), maxRunes)
}
