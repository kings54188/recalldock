package workcapture

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
)

var reDSHExitCode = regexp.MustCompile(`(?i)(?:exit(?:ed)?(?:\s+with)?\s+code|exit\s+status)\s*[:=]?\s*(-?\d+)`)

type dshEnvelope struct {
	Type string          `json:"type"`
	ID   string          `json:"id"`
	CWD  string          `json:"cwd"`
	Data json.RawMessage `json:"data"`
}

type dshTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type dshUserData struct {
	Content []dshTextBlock `json:"content"`
	Source  struct {
		Kind string `json:"kind"`
	} `json:"source"`
}

type dshTitleData struct {
	Title string `json:"title"`
}

type dshAssistantData struct {
	Message struct {
		Content []dshTextBlock `json:"content"`
	} `json:"message"`
	// Deliberately omit `stream` and `usage` to avoid allocating huge stream chunk arrays.
}

type dshTodoData struct {
	Todos []struct {
		Content string `json:"content"`
		Title   string `json:"title"`
		Status  string `json:"status"`
	} `json:"todos"`
}

type dshToolCallData struct {
	CallID    string          `json:"callId"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type dshToolResultData struct {
	Message struct {
		ToolCallID string         `json:"toolCallId"`
		IsError    bool           `json:"isError"`
		Content    []dshTextBlock `json:"content"`
	} `json:"message"`
	Meta struct {
		Path      string `json:"path"`
		Operation string `json:"operation"`
	} `json:"meta"`
}

type dshDeliverablesData struct {
	Files []struct {
		Path string `json:"path"`
	} `json:"files"`
}

type dshRetryData struct {
	Failure struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"failure"`
}

type dshPendingCall struct {
	name      string
	cmdSeq    int
	sensitive bool
}

func parseDSHSession(path, sessionID string) (*ParsedSession, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(128<<20))
	if err != nil {
		return nil, err
	}
	defer dec.Close()

	ps := &ParsedSession{
		Host:        HostDSH,
		SessionID:   sessionID,
		SessionPath: path,
	}

	limited := &countingLimitReader{r: dec, limit: dshMaxDecompressBytes}
	br := bufio.NewReaderSize(limited, 64*1024)
	pending := make(map[string]dshPendingCall, 32)
	pendingOrder := make([]string, 0, 32)
	nextSeq := 0

	for {
		line, oversized, err := readLineBounded(br, maxLineBytes)
		if oversized {
			ps.ParseWarnings = appendBounded(ps.ParseWarnings, "skipped oversized dsh event line", 4)
		} else if len(line) > 0 {
			processDSHLine(line, ps, pending, &pendingOrder, &nextSeq)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}

	if limited.hitLimit {
		ps.ParseWarnings = appendBounded(ps.ParseWarnings, "decompressed stream reached 64MiB safety cap", 4)
	}
	if ps.OriginalGoal == "" && ps.Title != "" {
		ps.OriginalGoal = ps.Title
	}
	return ps, nil
}

type countingLimitReader struct {
	r        io.Reader
	read     int64
	limit    int64
	hitLimit bool
}

func (c *countingLimitReader) Read(p []byte) (int, error) {
	if c.read >= c.limit {
		c.hitLimit = true
		return 0, io.EOF
	}
	rem := c.limit - c.read
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

func processDSHLine(line []byte, ps *ParsedSession, pending map[string]dshPendingCall, pendingOrder *[]string, nextSeq *int) {
	// Fast substring pre-filter: skip high-volume noise events without JSON unmarshaling.
	if !isRelevantDSHLine(line) {
		return
	}
	var env dshEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		return
	}

	switch env.Type {
	case "session":
		if ps.SessionID == "" && env.ID != "" {
			ps.SessionID = env.ID
		}

	case "session/title":
		var d dshTitleData
		if json.Unmarshal(env.Data, &d) == nil && strings.TrimSpace(d.Title) != "" {
			ps.Title = strings.TrimSpace(d.Title)
		}

	case "user/message":
		var d dshUserData
		if json.Unmarshal(env.Data, &d) != nil {
			return
		}
		// Drop DSH system/runtime injected user/message boilerplate
		// (time-context, agent-instructions, runtime-context, skill-catalog, tool-jobs, user-approval).
		if kind := strings.ToLower(strings.TrimSpace(d.Source.Kind)); kind != "" && kind != "user" {
			return
		}
		text := joinDSHTextBlocks(d.Content)
		if text == "" || isDSHSystemBoilerplate(text) {
			return
		}
		ps.Telemetry.TotalSteps++
		ps.Telemetry.TotalUserTurns++
		if ps.OriginalGoal == "" {
			ps.OriginalGoal = text
		}
		ps.RecentTurns = appendBoundedTurn(ps.RecentTurns, InteractionTurn{User: text}, 2)

	case "assistant/message":
		var d dshAssistantData
		if json.Unmarshal(env.Data, &d) != nil {
			return
		}
		text := joinDSHTextBlocks(d.Message.Content)
		if text == "" {
			return
		}
		ps.Telemetry.TotalSteps++
		if len(ps.RecentTurns) == 0 {
			ps.RecentTurns = append(ps.RecentTurns, InteractionTurn{Assistant: text})
		} else {
			ps.RecentTurns[len(ps.RecentTurns)-1].Assistant = text
		}

	case "todo/write":
		var d dshTodoData
		if json.Unmarshal(env.Data, &d) == nil && len(d.Todos) > 0 {
			items := make([]ChecklistItem, 0, len(d.Todos))
			for _, td := range d.Todos {
				title := firstNonEmptyString(td.Content, td.Title)
				if title == "" {
					continue
				}
				items = append(items, ChecklistItem{Title: title, Status: td.Status})
			}
			if len(items) > 0 {
				ps.Checklist = normalizeChecklist(items)
			}
		}

	case "tool/call":
		var d dshToolCallData
		if json.Unmarshal(env.Data, &d) != nil {
			return
		}
		ps.Telemetry.TotalSteps++
		args := parseDSHArgumentsMap(d.Arguments)
		name := strings.ToLower(strings.TrimSpace(d.Name))
		switch name {
		case "todo_write":
			if rawTodos, ok := args["todos"]; ok {
				var wrap struct {
					Todos []struct {
						Content string `json:"content"`
						Title   string `json:"title"`
						Status  string `json:"status"`
					} `json:"todos"`
				}
				if json.Unmarshal(rawTodos, &wrap.Todos) == nil && len(wrap.Todos) > 0 {
					items := make([]ChecklistItem, 0, len(wrap.Todos))
					for _, td := range wrap.Todos {
						if title := firstNonEmptyString(td.Content, td.Title); title != "" {
							items = append(items, ChecklistItem{Title: title, Status: td.Status})
						}
					}
					if len(items) > 0 {
						ps.Checklist = normalizeChecklist(items)
					}
				}
			}
		case "edit", "write", "edit_file", "write_file", "apply_patch", "str_replace":
			p := firstNonEmptyString(
				jsonRawString(args["file_path"]),
				jsonRawString(args["path"]),
				jsonRawString(args["Path"]),
			)
			if p != "" {
				ps.Telemetry.TotalEdits++
				recordTelemetryEdit(&ps.Telemetry, p)
				if IsSensitivePath(p) {
					ps.SkippedSensitive++
					ps.RecentFileEdits = appendBoundedFileEdit(ps.RecentFileEdits, FileChangeEvent{Tool: name, Path: redactedSensitivePath}, 8)
				} else {
					ps.RecentFileEdits = appendBoundedFileEdit(ps.RecentFileEdits, FileChangeEvent{Tool: name, Path: p}, 8)
				}
			}
		case "bash", "shell", "run_command":
			cmdLine := firstNonEmptyString(jsonRawString(args["command"]), jsonRawString(args["CommandLine"]))
			desc := firstNonEmptyString(jsonRawString(args["description"]), jsonRawString(args["toolSummary"]))
			if cmdLine == "" {
				return
			}
			ps.Telemetry.TotalCommands++
			sens := commandTouchesSensitivePath(cmdLine)
			if sens {
				ps.SkippedSensitive++
				cmdLine = "[command touching sensitive path omitted]"
			}
			*nextSeq++
			ev := CommandEvent{seq: *nextSeq, Command: cmdLine, Summary: desc}
			ps.RecentCommands = appendBoundedCommand(ps.RecentCommands, ev, 6)
			if d.CallID != "" {
				registerDSHPending(pending, pendingOrder, d.CallID, dshPendingCall{
					name:      name,
					cmdSeq:    ev.seq,
					sensitive: sens,
				})
			}
		}

	case "tool/result":
		var d dshToolResultData
		if json.Unmarshal(env.Data, &d) != nil {
			return
		}
		// Record write/edit operations from result metadata if missed earlier.
		if d.Meta.Path != "" && (d.Meta.Operation == "write" || d.Meta.Operation == "edit" || d.Meta.Operation == "create") {
			if IsSensitivePath(d.Meta.Path) {
				ps.SkippedSensitive++
				ps.RecentFileEdits = appendBoundedFileEdit(ps.RecentFileEdits, FileChangeEvent{Tool: d.Meta.Operation, Path: redactedSensitivePath}, 8)
			} else {
				ps.RecentFileEdits = appendBoundedFileEdit(ps.RecentFileEdits, FileChangeEvent{Tool: d.Meta.Operation, Path: d.Meta.Path}, 8)
			}
		}
		pc, matched := pending[d.Message.ToolCallID]
		if matched {
			delete(pending, d.Message.ToolCallID)
		}
		text := joinDSHTextBlocks(d.Message.Content)
		isErr := d.Message.IsError
		var exitCode *int
		if m := reDSHExitCode.FindStringSubmatch(text); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil {
				exitCode = &n
				if n != 0 {
					isErr = true
				}
			}
		}
		if matched {
			if cmd := findCommandBySeq(ps.RecentCommands, pc.cmdSeq); cmd != nil {
				if exitCode != nil {
					cmd.ExitCode = exitCode
				}
				if isErr {
					cmd.IsError = true
					ps.Telemetry.TotalCommandErrors++
					ps.Telemetry.ConsecutiveFailures++
					ps.Telemetry.RecentErrorEvents++
					recordTelemetryFailingCmd(&ps.Telemetry, cmd.Command)
					if pc.sensitive {
						ps.SkippedSensitive++
						cmd.ErrorText = "[output omitted: sensitive path]"
					} else {
						snippet := tailErrorLines(text, 360)
						cmd.ErrorText = snippet
						if snippet != "" {
							ps.RecentErrors = appendBounded(ps.RecentErrors, snippet, 4)
						}
					}
				} else {
					ps.Telemetry.ConsecutiveFailures = 0
				}
			}
		} else if isErr && text != "" {
			ps.Telemetry.RecentErrorEvents++
			if IsSensitivePath(d.Meta.Path) {
				ps.SkippedSensitive++
			} else if snippet := tailErrorLines(text, 320); snippet != "" {
				ps.RecentErrors = appendBounded(ps.RecentErrors, snippet, 4)
			}
		}

	case "deliverables/presented":
		var d dshDeliverablesData
		if json.Unmarshal(env.Data, &d) == nil {
			for _, f := range d.Files {
				if f.Path == "" {
					continue
				}
				if IsSensitivePath(f.Path) {
					ps.SkippedSensitive++
					continue
				}
				ps.RecentFileEdits = appendBoundedFileEdit(ps.RecentFileEdits, FileChangeEvent{Tool: "deliverable", Path: f.Path}, 8)
			}
		}

	case "llm/retry":
		var d dshRetryData
		if json.Unmarshal(env.Data, &d) == nil && strings.TrimSpace(d.Failure.Message) != "" {
			msg := strings.TrimSpace(d.Failure.Message)
			if d.Failure.Code != "" {
				msg = d.Failure.Code + ": " + msg
			}
			ps.RecentErrors = appendBounded(ps.RecentErrors, "llm/retry "+clipRunes(msg, 220), 4)
		}
	}
}

func isRelevantDSHLine(line []byte) bool {
	// Check event types we care about; skip step/start, step/end, job/*,
	// request/*, assistant/attempt, permission/*, sandbox/*, compaction/prune.
	for _, needle := range [][]byte{
		[]byte(`"type":"session"`),
		[]byte(`"type":"session/title"`),
		[]byte(`"type":"user/message"`),
		[]byte(`"type":"assistant/message"`),
		[]byte(`"type":"todo/write"`),
		[]byte(`"type":"tool/call"`),
		[]byte(`"type":"tool/result"`),
		[]byte(`"type":"deliverables/presented"`),
		[]byte(`"type":"llm/retry"`),
		// Also tolerate pretty/spaced JSON in tests or alternate serializers:
		[]byte(`"type": "session"`),
		[]byte(`"type": "session/title"`),
		[]byte(`"type": "user/message"`),
		[]byte(`"type": "assistant/message"`),
		[]byte(`"type": "todo/write"`),
		[]byte(`"type": "tool/call"`),
		[]byte(`"type": "tool/result"`),
		[]byte(`"type": "deliverables/presented"`),
		[]byte(`"type": "llm/retry"`),
	} {
		if bytes.Contains(line, needle) {
			return true
		}
	}
	return false
}

func joinDSHTextBlocks(blocks []dshTextBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type != "" && b.Type != "text" {
			continue
		}
		if t := strings.TrimSpace(b.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

func isDSHSystemBoilerplate(text string) bool {
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "<system-reminder>") ||
		strings.HasPrefix(trimmed, "Time sampled while preparing turn ")
}

func parseDSHArgumentsMap(raw json.RawMessage) map[string]json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err == nil {
		return m
	}
	// DSH stores tool/call arguments as a JSON-encoded string.
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err == nil && strings.TrimSpace(encoded) != "" {
		if err := json.Unmarshal([]byte(encoded), &m); err == nil {
			return m
		}
	}
	return nil
}

func registerDSHPending(m map[string]dshPendingCall, order *[]string, id string, call dshPendingCall) {
	if len(m) >= 64 && len(*order) > 0 {
		evict := (*order)[0]
		*order = (*order)[1:]
		delete(m, evict)
	}
	m[id] = call
	*order = append(*order, id)
}

func tailErrorLines(text string, maxRunes int) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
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
	return tailRunes(strings.Join(kept, " | "), maxRunes)
}
