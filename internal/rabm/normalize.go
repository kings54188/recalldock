package rabm

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

type StepEvent struct {
	ToolName        string `json:"tool_name"`
	ToolCat         string `json:"tool_cat"`
	ExactSig        string `json:"exact_sig"`
	TargetSig       string `json:"target_sig"`
	TargetHint      string `json:"target_hint,omitempty"`
	IsError         bool   `json:"is_error"`
	ErrSig          string `json:"err_sig,omitempty"`
	OutBytes        int    `json:"out_bytes"`
	IsProgress      bool   `json:"is_progress"`
	IsAsyncWait     bool   `json:"is_async_wait"`
	IsResourceSpawn bool   `json:"is_resource_spawn"`
	IsReadOnlyDiag  bool   `json:"is_readonly_diag"`
	ReadsContextDoc bool   `json:"reads_context_doc"`
	ViaGateway      bool   `json:"via_gateway,omitempty"`
}

var (
	shellPrefixRe = regexp.MustCompile(`^(?:\s*(?:cd\s+[^;&|]+\s*(?:&&|;)\s*|export\s+[A-Za-z_][A-Za-z0-9_]*=[^;&|]+\s*(?:&&|;)?\s*|set\s+-[a-z]+\s*(?:&&|;)\s*))+`)
	quotedStrRe   = regexp.MustCompile(`"[^"]*"|'[^']*'`)
	absPathRe     = regexp.MustCompile(`/[A-Za-z0-9_./~-]+/([A-Za-z0-9_.-]+)`)
	digitsRe      = regexp.MustCompile(`\b\d+\b`)
	fileHintRe    = regexp.MustCompile(`/([A-Za-z0-9_.-]+\.[A-Za-z0-9]{1,6})\b`)
	spawnCmdRe    = regexp.MustCompile(`\b(google-chrome|google-chrome-stable|chromium|firefox|xdg-open|xdotool|kdotool|ydotool|spectacle|grim|scrot|(?:open|new)-[A-Za-z0-9_-]*tab)\b`)
	pollCmdRe     = regexp.MustCompile(`^\s*sleep\b|\bps\s+|\bpgrep\b|\btail\s+-n`)
	testBuildRe   = regexp.MustCompile(`\b(go\s+test|go\s+vet|pytest|python3?\s+-m\s+unittest|python3?\s+-m\s+pytest|npm\s+test|pnpm\s+test|cargo\s+test|make\s+test|git\s+status|git\s+diff)\b`)
	benignRedirRe = regexp.MustCompile(`\b[12]?>&\d+|\b[12]?>\s*/dev/null\b`)
	writeShellRe  = regexp.MustCompile(`(?:>>?|<<|\btee\b|\brm\b|\bmv\b|\bcp\b|\bsed\s+-i|\bchmod\b|\bmkdir\b|\btouch\b|\bcurl\b.*-X\s*(?:POST|PUT|DELETE))`)
	readOnlyVerb  = map[string]bool{
		"ls": true, "cat": true, "head": true, "tail": true, "grep": true, "rg": true,
		"find": true, "stat": true, "wc": true, "pwd": true, "which": true, "echo": true,
		"ps": true, "pgrep": true,
	}
)

func shortHash(s string, n int) string {
	sum := sha256.Sum256([]byte(s))
	h := hex.EncodeToString(sum[:])
	if n > 0 && n < len(h) {
		return h[:n]
	}
	return h
}

func stripShellBoilerplate(cmd string) string {
	s := strings.TrimSpace(cmd)
	for i := 0; i < 4; i++ {
		ns := strings.TrimSpace(shellPrefixRe.ReplaceAllString(s, ""))
		if ns == s {
			break
		}
		s = ns
	}
	return s
}

func normalizeBash(cmd string) (cat, exactSig, targetSig, hint string, isWait, isSpawn, isProg, isRO, readsCtx bool) {
	core := stripShellBoilerplate(cmd)
	fields := strings.Fields(core)
	verb := "empty"
	if len(fields) > 0 {
		verb = filepath.Base(fields[0])
	}
	lowerCore := strings.ToLower(core)
	if verb == "recalldock" {
		sub := ""
		if len(fields) > 1 {
			sub = strings.ToLower(fields[1])
		}
		sub2 := ""
		if len(fields) > 2 {
			sub2 = strings.ToLower(fields[2])
		}
		readsCtx = sub == "work" || sub == "search" || sub == "context" || sub == "stats" || sub == "memory" || sub == "projects"
		isCheckpoint := sub == "work" && sub2 == "checkpoint"
		isGuardsMut := sub == "guards" && (sub2 == "enable" || sub2 == "on" || sub2 == "disable" || sub2 == "off" || sub2 == "set" || sub2 == "allowlist" || sub2 == "reset")
		return "recalldock", "sh:recalldock:" + sub, "rd:" + sub, "recalldock:" + sub, false, false, isCheckpoint, !isCheckpoint && !isGuardsMut, readsCtx
	}
	if strings.Contains(lowerCore, "agents.md") || strings.Contains(lowerCore, "claude.md") || strings.Contains(lowerCore, "recalldock work") || strings.Contains(lowerCore, "recalldock search") || strings.Contains(lowerCore, "recalldock context") {
		readsCtx = true
	}

	masked := quotedStrRe.ReplaceAllString(core, "<S>")
	masked = absPathRe.ReplaceAllString(masked, "/<P>/$1")
	masked = digitsRe.ReplaceAllString(masked, "<N>")
	hExact := shortHash(masked, 10)

	hint = verb
	if m := fileHintRe.FindStringSubmatch(core); len(m) > 1 {
		hint = m[1]
	}
	hTarget := shortHash(verb+":"+hint, 8)

	isSpawn = spawnCmdRe.MatchString(core)
	isPoll := pollCmdRe.MatchString(core)
	isProg = testBuildRe.MatchString(core)

	if isSpawn {
		cat = "gui_browser"
	} else if isPoll {
		cat = "bash_poll"
	} else {
		cat = "bash_exec"
	}
	isWait = isPoll && !isSpawn
	isGitRO := verb == "git" && len(fields) > 1 && (fields[1] == "status" || fields[1] == "diff" || fields[1] == "log" || fields[1] == "branch")
	cleanedForWrite := benignRedirRe.ReplaceAllString(core, " ")
	isRO = !isSpawn && !writeShellRe.MatchString(cleanedForWrite) && (readOnlyVerb[verb] || isGitRO || readsCtx)
	return cat, "sh:" + verb + ":" + hExact, "sh:" + hTarget, hint, isWait, isSpawn, isProg, isRO, readsCtx
}

// NormalizeErrorSig computes a bounded 8-hex digest for an error string.
func NormalizeErrorSig(isError bool, errText string) string {
	if !isError || strings.TrimSpace(errText) == "" {
		return ""
	}
	normErr := digitsRe.ReplaceAllString(strings.TrimSpace(errText), "<N>")
	if len(normErr) > 200 {
		normErr = normErr[:200]
	}
	return shortHash(normErr, 8)
}

// FinalizeStepEvent applies PostToolUse completion metadata (isError, errText, outBytes)
// to a pre-normalized StepEvent without needing to persist raw PreToolUse arguments.
func FinalizeStepEvent(base StepEvent, isError bool, errText string, outBytes int) StepEvent {
	ev := base
	ev.IsError = isError
	ev.OutBytes = outBytes
	ev.ErrSig = NormalizeErrorSig(isError, errText)
	if isError {
		ev.IsProgress = false
	}
	return ev
}

// NormalizeToolCall maps a host tool invocation (Antigravity, DSH, Claude, Codex)
// into a privacy-safe StepEvent without persisting raw command arguments or file contents.
func NormalizeToolCall(toolName string, args map[string]any, isError bool, errText string, outBytes int) StepEvent {
	nm := strings.TrimSpace(toolName)
	ev := StepEvent{
		ToolName: nm,
		IsError:  isError,
		OutBytes: outBytes,
		ErrSig:   NormalizeErrorSig(isError, errText),
	}

	strArg := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k]; ok && v != nil {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					return s
				}
			}
		}
		return ""
	}

	sortedKeysSig := func(m map[string]any) string {
		if len(m) == 0 {
			return "empty"
		}
		ks := make([]string, 0, len(m))
		for k, v := range m {
			valShape := ""
			if s, ok := v.(string); ok {
				ms := digitsRe.ReplaceAllString(s, "<N>")
				if len(ms) > 64 {
					ms = ms[:64]
				}
				valShape = shortHash(ms, 6)
			}
			ks = append(ks, k+"="+valShape)
		}
		sort.Strings(ks)
		return shortHash(strings.Join(ks, "&"), 8)
	}

	lowerName := strings.ToLower(nm)

	switch {
	case nm == "bash" || nm == "Bash" || nm == "run_command":
		cmd := strArg("command", "CommandLine", "cmd")
		cat, esig, tsig, hint, isWait, isSpawn, isProg, isRO, readsCtx := normalizeBash(cmd)
		ev.ToolCat = cat
		ev.ExactSig = esig
		ev.TargetSig = tsig
		ev.TargetHint = hint
		ev.IsAsyncWait = isWait
		ev.IsResourceSpawn = isSpawn
		ev.IsProgress = isProg && !isError
		ev.IsReadOnlyDiag = isRO
		ev.ReadsContextDoc = readsCtx

	case nm == "edit" || nm == "write" || nm == "Edit" || nm == "Write" || nm == "MultiEdit" ||
		nm == "str_replace_editor" || nm == "apply_patch" || nm == "edit_file" || nm == "write_file":
		p := filepath.Base(strArg("path", "file_path", "Path", "TargetFile"))
		if p == "" || p == "." {
			p = "file"
		}
		ev.ToolCat = "edit"
		ev.TargetHint = p
		ev.ExactSig = "edit:" + p + ":" + sortedKeysSig(args)
		ev.TargetSig = "edit:" + p
		ev.IsProgress = !isError

	case nm == "read" || nm == "glob" || nm == "grep" || nm == "ls" || nm == "Read" || nm == "Grep" || nm == "Glob" ||
		nm == "read_file" || nm == "view_file" || nm == "grep_search" || nm == "find_by_name" || nm == "list_dir":
		p := filepath.Base(strArg("path", "file_path", "Path", "SearchPath", "pattern", "Query"))
		if p == "" || p == "." {
			p = "dir"
		}
		lp := strings.ToLower(p)
		ev.ToolCat = "read"
		ev.TargetHint = p
		ev.ExactSig = lowerName + ":" + p + ":" + sortedKeysSig(args)
		ev.TargetSig = "read:" + p
		ev.IsReadOnlyDiag = true
		if lp == "agents.md" || lp == "claude.md" || lp == "gemini.md" || strings.Contains(lp, "skill.md") {
			ev.ReadsContextDoc = true
		}

	case strings.Contains(lowerName, "recalldock") || nm == "call_mcp_tool" || isRecallDockBuiltinToolName(lowerName):
		srv := strings.ToLower(strArg("server", "ServerName"))
		tl := strArg("tool", "ToolName")
		if tl == "" {
			tl = nm
		}
		ltl := strings.ToLower(tl)
		isGatewayWrapper := lowerName == "tools_call" || strings.HasSuffix(lowerName, "__tools_call") || strings.HasSuffix(lowerName, ":tools_call") ||
			(nm == "call_mcp_tool" && strings.Contains(srv, "recalldock") && ltl == "tools_call")
		if isGatewayWrapper {
			// Inspect nested `arguments` when call_mcp_tool wraps RecallDock Gateway's tools_call
			nestedSrv := srv
			nestedTl := ltl
			if nestedArgs, ok := args["Arguments"].(map[string]any); ok {
				if s, ok := nestedArgs["server"].(string); ok && s != "" {
					nestedSrv = strings.ToLower(s)
				}
				if t, ok := nestedArgs["tool"].(string); ok && t != "" {
					nestedTl = strings.ToLower(t)
				}
			}
			if nestedSrv == "recalldock-memory" || nestedSrv == "recalldock_gateway" || strings.HasPrefix(nestedTl, "mem_") || strings.HasPrefix(nestedTl, "work_") {
				ev.ToolCat = "recalldock"
				ev.TargetHint = nestedTl
				ev.ExactSig = "rd:" + nestedTl
				ev.TargetSig = "rd:" + nestedTl
				ev.IsReadOnlyDiag = true
				ev.ReadsContextDoc = true
				ev.ViaGateway = true
				if strings.Contains(nestedTl, "checkpoint") || strings.Contains(nestedTl, "commit") {
					ev.IsProgress = !isError
				}
			} else {
				// External MCP backend routed via RecallDock Gateway tools_call!
				ev.ViaGateway = true
				if strings.Contains(nestedSrv, "lcu") || strings.Contains(nestedSrv, "kwin") || strings.Contains(nestedSrv, "computer-use") {
					ev.ToolCat = "gui_browser"
					ev.IsResourceSpawn = true
				} else {
					ev.ToolCat = "other"
				}
				ev.TargetHint = nestedTl
				ev.ExactSig = "mcp:" + nestedSrv + "." + nestedTl + ":" + sortedKeysSig(args)
				ev.TargetSig = "mcp:" + nestedSrv + "." + nestedTl
			}
		} else if strings.Contains(srv, "lcu") || strings.Contains(srv, "kwin") || strings.Contains(srv, "computer-use") ||
			strings.Contains(lowerName, "lcu") || strings.Contains(lowerName, "kwin") || strings.Contains(lowerName, "computer_use") {
			ev.ToolCat = "gui_browser"
			ev.TargetHint = tl
			ev.ExactSig = "gui:" + ltl + ":" + sortedKeysSig(args)
			ev.TargetSig = "gui:" + ltl
			ev.IsResourceSpawn = true
		} else if strings.Contains(srv, "recalldock") || strings.Contains(lowerName, "recalldock") || isRecallDockBuiltinToolName(lowerName) || isRecallDockBuiltinToolName(ltl) {
			ev.ToolCat = "recalldock"
			ev.TargetHint = tl
			ev.ExactSig = "rd:" + ltl
			ev.TargetSig = "rd:" + ltl
			ev.IsReadOnlyDiag = true
			ev.ReadsContextDoc = true
			if strings.Contains(ltl, "checkpoint") || strings.Contains(ltl, "commit") {
				ev.IsProgress = !isError
			}
		} else {
			ev.ToolCat = "other"
			ev.TargetHint = tl
			ev.ExactSig = "mcp:" + srv + "." + ltl + ":" + sortedKeysSig(args)
			ev.TargetSig = "mcp:" + srv + "." + ltl
		}

	case nm == "read_image" || strings.Contains(lowerName, "browser") || strings.Contains(lowerName, "screenshot") || strings.Contains(lowerName, "cua"):
		ev.ToolCat = "gui_browser"
		ev.TargetHint = nm
		ev.ExactSig = "gui:" + lowerName + ":" + sortedKeysSig(args)
		ev.TargetSig = "gui:" + lowerName
		ev.IsResourceSpawn = true

	case nm == "job_output" || nm == "wait_agent" || nm == "manage_task":
		act := strings.ToLower(strArg("Action", "action"))
		ev.ToolCat = "bash_poll"
		ev.ExactSig = lowerName + ":" + sortedKeysSig(args)
		ev.TargetSig = "wait:" + lowerName
		ev.IsAsyncWait = act == "" || act == "status" || act == "list"
		ev.IsReadOnlyDiag = ev.IsAsyncWait

	case nm == "enter_plan_mode" || nm == "exit_plan_mode" || nm == "todo_write" || nm == "update_steps" || nm == "TodoWrite":
		ev.ToolCat = "meta_plan"
		ev.ExactSig = "plan:" + lowerName
		ev.TargetSig = "meta_plan"
		ev.IsReadOnlyDiag = true

	case nm == "subagent" || nm == "spawn" || nm == "invoke_subagent" || nm == "Task":
		ev.ToolCat = "subagent"
		ev.ExactSig = "sub:" + sortedKeysSig(args)
		ev.TargetSig = "subagent"
		ev.IsResourceSpawn = true

	case nm == "web_search" || nm == "web_fetch" || nm == "search_web":
		ev.ToolCat = "web"
		ev.ExactSig = lowerName + ":" + sortedKeysSig(args)
		ev.TargetSig = "web:" + lowerName
		ev.IsReadOnlyDiag = true

	default:
		ev.ToolCat = "other"
		ev.ExactSig = lowerName + ":" + sortedKeysSig(args)
		ev.TargetSig = "other:" + lowerName
	}

	if isError {
		ev.IsProgress = false
	}
	return ev
}

func isRecallDockBuiltinToolName(lower string) bool {
	switch lower {
	case "tools_find", "tools_describe", "tools_call", "tools_release",
		"work_find", "work_read", "work_checkpoint",
		"mem_search", "mem_context", "mem_get_observation", "mem_commit_session",
		"mem_current_project", "mem_timeline", "mem_stats", "mem_doctor":
		return true
	}
	return strings.HasPrefix(lower, "mem_") || strings.HasPrefix(lower, "work_")
}
