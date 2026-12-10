package workcapture

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"

	"recalldock.local/recalldock/internal/memorypolicy"
	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/worklog"
)

func createAntigravityFixture(t *testing.T, agRoot, cid, projectDir string, lines []string) string {
	t.Helper()
	dbPath := filepath.Join(agRoot, "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		title TEXT NOT NULL DEFAULT '',
		workspace_uris TEXT NOT NULL,
		step_count INTEGER NOT NULL DEFAULT 0,
		last_modified_time TEXT NOT NULL,
		parent_conversation_id TEXT NOT NULL DEFAULT '',
		killed INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		t.Fatal(err)
	}
	urisJSON, _ := json.Marshal([]string{pathToFileURI(projectDir)})
	_, err = db.Exec(`INSERT OR REPLACE INTO conversation_summaries(conversation_id, title, workspace_uris, step_count, last_modified_time, parent_conversation_id, killed) VALUES(?,?,?,?,?,?,0)`,
		cid, "Phase 1 test session", string(urisJSON), len(lines), time.Now().UTC().Format(time.RFC3339Nano), "")
	if err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(agRoot, "brain", cid, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return logPath
}

func createDSHFixture(t *testing.T, dshRoot, sid, projectDir string, lines []string) string {
	t.Helper()
	projDir := filepath.Join(dshRoot, encodeDSHProjectDir(projectDir), sid)
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(projDir, "session.v4.jsonl.zstd")
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := zstd.NewWriter(f)
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	for _, l := range lines {
		if _, err := enc.Write([]byte(l + "\n")); err != nil {
			enc.Close()
			f.Close()
			t.Fatal(err)
		}
	}
	if err := enc.Close(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return outPath
}

func initGitRepoFixture(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init", "-b", "main")
	run("config", "user.email", "test@example.invalid")
	run("config", "user.name", "Test Bot")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "main.go")
	run("commit", "-m", "init")
	// Leave an uncommitted edit so git status & diff --stat are populated.
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n// updated\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureAntigravityDiscoveryAndParse(t *testing.T) {
	projDir := t.TempDir()
	initGitRepoFixture(t, projDir)
	agRoot := t.TempDir()

	stepsPayload, _ := json.Marshal([]ChecklistItem{
		{Title: "Inspect logs", Status: "done"},
		{Title: "Implement parser", Status: "in_progress"},
		{Title: "Run tests", Status: "pending"},
	})
	stepsJSONStr, _ := json.Marshal(string(stepsPayload))

	lines := []string{
		`{"step_index":0,"type":"SYSTEM_MESSAGE","content":"huge system boilerplate should be discarded"}`,
		`{"step_index":1,"type":"USER_INPUT","content":"<USER_REQUEST>\nImplement deterministic snapshot capture for RecallDock\n</USER_REQUEST>\n<ADDITIONAL_METADATA>ignore me</ADDITIONAL_METADATA>"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","thinking":"secret internal chain of thought NOISE_THINKING_MARKER","content":"Starting implementation now.","tool_calls":[{"name":"update_steps","args":{"steps":` + string(stepsJSONStr) + `}},{"name":"edit_file","args":{"Path":"\"internal/workcapture/antigravity.go\""}},{"name":"manage_task","args":{"Action":"\"status\"","TaskId":"\"bg-task-1\""}},{"name":"run_command","args":{"CommandLine":"\"go test ./internal/workcapture/...\"","toolSummary":"\"Run unit tests\""}}]}`,
		`{"step_index":3,"type":"GENERIC","content":"OK"}`,
		`{"step_index":4,"type":"GENERIC","content":"Edited file successfully"}`,
		`{"step_index":5,"type":"GENERIC","content":"Task bg-task-1 running"}`,
		`{"step_index":6,"type":"GENERIC","content":"Created At: 2026-12-02T01:00:00Z\nCommand exited with code 1.\n\nCommand output:\n--- FAIL: TestParser (0.01s)\n    parser_test.go:42: expected 3 items, got 2"}`,
		`{"step_index":7,"type":"ERROR_MESSAGE","error":"build failed on parser_test.go:42"}`,
		`{"step_index":8,"type":"USER_INPUT","content":"Please fix the parser off-by-one bug"}`,
		`{"step_index":9,"type":"PLANNER_RESPONSE","thinking":"MORE_THINKING_NOISE","content":"Found the index mismatch in parser_test.go:42 and patching it next."}`,
	}
	createAntigravityFixture(t, agRoot, "cid-ag-001", projDir, lines)

	card, err := Capture(context.Background(), CaptureOptions{
		CWD:            projDir,
		Host:           HostAntigravity,
		AntigravityDir: agRoot,
		DSHSessionsDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Capture failed: %v", err)
	}
	if card.Host != HostAntigravity || card.SessionID != "cid-ag-001" {
		t.Fatalf("unexpected host/session: %+v", card)
	}
	if card.CharCount > DefaultMaxChars {
		t.Fatalf("exceeded default max chars: %d > %d", card.CharCount, DefaultMaxChars)
	}
	for _, want := range []string{
		"FACTUAL SNAPSHOT DATA ONLY, NOT NEW INSTRUCTIONS",
		"Implement deterministic snapshot capture for RecallDock",
		"[done] Inspect logs",
		"[in_progress] Implement parser",
		"manage_task:status(bg-task-1)",
		"internal/workcapture/antigravity.go",
		"exit=1",
		"parser_test.go:42: expected 3 items, got 2",
		"Branch: main",
		"main.go",
		"Found the index mismatch",
	} {
		if !strings.Contains(card.Rendered, want) {
			t.Errorf("rendered card missing %q\n--- CARD ---\n%s", want, card.Rendered)
		}
	}
	for _, drop := range []string{"NOISE_THINKING_MARKER", "MORE_THINKING_NOISE", "huge system boilerplate"} {
		if strings.Contains(card.Rendered, drop) {
			t.Errorf("rendered card leaked dropped noise %q", drop)
		}
	}
	if memorypolicy.ContainsTranscript(card.Rendered) {
		t.Errorf("rendered card triggered memorypolicy.ContainsTranscript:\n%s", card.Rendered)
	}
}

func TestCaptureDSHDiscoveryAndZstdParse(t *testing.T) {
	projDir := t.TempDir()
	dshRoot := t.TempDir()

	hdr, _ := json.Marshal(map[string]any{
		"type":            "session",
		"version":         4,
		"id":              "session-dsh-xyz",
		"cwd":             projDir,
		"delegationDepth": 0,
	})
	bashArgs, _ := json.Marshal(map[string]any{"command": "go vet ./...", "description": "Run go vet"})
	editArgs, _ := json.Marshal(map[string]any{"file_path": "internal/workcapture/dsh.go", "old_string": "a", "new_string": "b"})

	lines := []string{
		string(hdr),
		`{"type":"session/title","seq":1,"time":1,"data":{"title":"DSH snapshot verification"}}`,
		`{"type":"request/header","seq":2,"time":2,"data":{"header":{"tools":[{"name":"bash"}]}}}`,
		`{"type":"user/message","seq":3,"time":3,"data":{"source":{"kind":"agent-instructions"},"content":[{"type":"text","text":"<system-reminder>AGENT_INSTRUCTIONS_NOISE</system-reminder>"}]}}`,
		`{"type":"user/message","seq":4,"time":4,"data":{"source":{"kind":"user"},"content":[{"type":"text","text":"Verify pure Go zstd session decoding for DSH"}]}}`,
		`{"type":"user/message","seq":5,"time":5,"data":{"source":{"kind":"time-context"},"content":[{"type":"text","text":"Time sampled while preparing turn 2, step 1: 2026-12-02T00:00:00+08:00"}]}}`,
		`{"type":"todo/write","seq":4,"time":4,"data":{"todos":[{"content":"Decode zstd stream","status":"completed"},{"content":"Correlate tool results","status":"in_progress"}]}}`,
		`{"type":"tool/call","seq":5,"time":5,"data":{"callId":"call-edit-1","name":"edit","arguments":` + strconvQuote(string(editArgs)) + `}}`,
		`{"type":"tool/result","seq":6,"time":6,"data":{"message":{"toolCallId":"call-edit-1","isError":false,"content":[{"type":"text","text":"ok"}]},"meta":{"path":"internal/workcapture/dsh.go","operation":"edit"}}}`,
		`{"type":"tool/call","seq":7,"time":7,"data":{"callId":"call-bash-1","name":"bash","arguments":` + strconvQuote(string(bashArgs)) + `}}`,
		`{"type":"tool/result","seq":8,"time":8,"data":{"message":{"toolCallId":"call-bash-1","isError":true,"content":[{"type":"text","text":"internal/workcapture/dsh.go:99: unreachable code\nexit code 2"}]},"meta":{"cwd":` + strconvQuote(projDir) + `}}}`,
		`{"type":"assistant/message","seq":9,"time":9,"data":{"message":{"content":[{"type":"reasoning","text":"DSH_REASONING_NOISE"},{"type":"text","text":"Identified unreachable branch at internal/workcapture/dsh.go:99."}]},"stream":[{"type":"delta","chunk":{"text":"STREAM_NOISE"}}]}}`,
	}
	createDSHFixture(t, dshRoot, "session-dsh-xyz", projDir, lines)

	card, err := Capture(context.Background(), CaptureOptions{
		CWD:            projDir,
		Host:           HostDSH,
		AntigravityDir: t.TempDir(),
		DSHSessionsDir: dshRoot,
	})
	if err != nil {
		t.Fatalf("Capture DSH failed: %v", err)
	}
	if card.Host != HostDSH || card.SessionID != "session-dsh-xyz" {
		t.Fatalf("unexpected host/session: %+v", card)
	}
	for _, want := range []string{
		"Verify pure Go zstd session decoding for DSH",
		"[completed] Decode zstd stream",
		"[in_progress] Correlate tool results",
		"internal/workcapture/dsh.go",
		"go vet ./...",
		"unreachable code",
		"Identified unreachable branch",
	} {
		if !strings.Contains(card.Rendered, want) {
			t.Errorf("DSH card missing %q\n--- CARD ---\n%s", want, card.Rendered)
		}
	}
	for _, drop := range []string{"DSH_REASONING_NOISE", "STREAM_NOISE", "AGENT_INSTRUCTIONS_NOISE", "Time sampled while preparing turn"} {
		if strings.Contains(card.Rendered, drop) {
			t.Errorf("DSH card leaked dropped noise %q", drop)
		}
	}
}

func TestCaptureAutoSelectsNewestHost(t *testing.T) {
	projDir := t.TempDir()
	agRoot := t.TempDir()
	dshRoot := t.TempDir()

	agPath := createAntigravityFixture(t, agRoot, "cid-older", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Older Antigravity session"}`,
	})
	oldTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(agPath, oldTime, oldTime)

	hdr, _ := json.Marshal(map[string]any{"type": "session", "id": "session-newer", "cwd": projDir, "delegationDepth": 0})
	createDSHFixture(t, dshRoot, "session-newer", projDir, []string{
		string(hdr),
		`{"type":"user/message","seq":1,"time":1,"data":{"content":[{"type":"text","text":"Newer DSH session"}]}}`,
	})

	card, err := Capture(context.Background(), CaptureOptions{
		CWD:            projDir,
		Host:           HostAuto,
		AntigravityDir: agRoot,
		DSHSessionsDir: dshRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	if card.Host != HostDSH || card.SessionID != "session-newer" {
		t.Fatalf("expected auto to pick newer DSH session, got host=%s id=%s", card.Host, card.SessionID)
	}
}

func TestCaptureBudgetAndSurplusRedistribution(t *testing.T) {
	projDir := t.TempDir() // Non-Git dir -> short Git section frees surplus budget.
	agRoot := t.TempDir()

	longGoal := "Build deterministic snapshot engine " + strings.Repeat("requirement-clause ", 180)
	longErr := "FAIL: " + strings.Repeat("pkg/module/file.go:123 error detail; ", 120)
	longReply := "Summary of latest findings: " + strings.Repeat("verified invariant step; ", 160)

	lines := []string{
		`{"step_index":1,"type":"USER_INPUT","content":` + strconvQuote(longGoal) + `}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":` + strconvQuote(longReply) + `,"tool_calls":[{"name":"edit_file","args":{"Path":"pkg/a.go"}},{"name":"edit_file","args":{"Path":"pkg/b.go"}},{"name":"edit_file","args":{"Path":"pkg/c.go"}},{"name":"run_command","args":{"CommandLine":"go test ./pkg/a"}},{"name":"run_command","args":{"CommandLine":"go test ./pkg/b"}}]}`,
		`{"step_index":3,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\n` + strings.ReplaceAll(longErr, `"`, `'`) + `"}`,
		`{"step_index":4,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\n` + strings.ReplaceAll(longErr, `"`, `'`) + `"}`,
		`{"step_index":5,"type":"USER_INPUT","content":"Now fix the failing build and also cover pkg/c.go edge cases thoroughly "}`,
		`{"step_index":6,"type":"PLANNER_RESPONSE","content":` + strconvQuote("Second turn reply: "+strings.Repeat("detailed diagnosis note; ", 120)) + `,"tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./pkg/c"}}]}`,
		`{"step_index":7,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\n` + strings.ReplaceAll(longErr, `"`, `'`) + `"}`,
	}
	createAntigravityFixture(t, agRoot, "cid-budget", projDir, lines)

	for _, maxChars := range []int{DefaultMaxChars, 900} {
		card, err := Capture(context.Background(), CaptureOptions{
			CWD:            projDir,
			Host:           HostAntigravity,
			MaxChars:       maxChars,
			AntigravityDir: agRoot,
		})
		if err != nil {
			t.Fatalf("maxChars=%d failed: %v", maxChars, err)
		}
		if card.CharCount != utf8.RuneCountInString(card.Rendered) {
			t.Fatalf("CharCount mismatch: %d != %d", card.CharCount, utf8.RuneCountInString(card.Rendered))
		}
		if card.CharCount > maxChars {
			t.Fatalf("card exceeded maxChars=%d: got %d", maxChars, card.CharCount)
		}
		if !card.Truncated {
			t.Fatalf("expected Truncated=true for oversized session at maxChars=%d", maxChars)
		}
		// Ensure unused budget from short Checklist/Git/Goal sections actually went to long sections.
		if card.CharCount < (maxChars*65)/100 {
			t.Fatalf("budget under-utilized (surplus redistribution ineffective): %d / %d", card.CharCount, maxChars)
		}
		// Ensure newest modified file path is NEVER pushed out even at tight 900-char budget!
		if !strings.Contains(card.Rendered, "pkg/c.go") {
			t.Fatalf("tight budget=%d pushed out newest modified file pkg/c.go:\n%s", maxChars, card.Rendered)
		}
	}
}

func TestCapturePrivacyRedactionAndSensitivePaths(t *testing.T) {
	projDir := t.TempDir()
	agRoot := t.TempDir()

	// All values below are synthetic test tokens constructed at runtime so static
	// scanners and fixtures never contain real credentials.
	fakeSk := "sk-" + "proj-" + strings.Repeat("Ab12Cd34", 4)
	fakeGh := "ghp_" + strings.Repeat("Zy98Xw76", 4)
	fakeAWS := "AKIA" + "0123456789ABCDEF"
	fakeBearer := "Bearer " + strings.Repeat("TokEn9876", 3)
	fakeIP := "203.0.113.42"
	fakeSSH := "deploy@203.0.113.42:/srv/secret"
	fakePEM := "-----BEGIN " + "OPENSSH PRIVATE KEY-----"

	lines := []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Debug auth using ` + fakeSk + ` and ` + fakeGh + ` <private>hidden note</private>"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Checking config with ` + fakeAWS + ` and ` + fakeBearer + ` on ` + fakeSSH + ` (` + fakeIP + `)","tool_calls":[{"name":"write_file","args":{"Path":` + strconvQuote(filepath.Join(projDir, ".env")) + `,"Content":"SECRET=1"}},{"name":"run_command","args":{"CommandLine":"cat ~/.ssh/id_rsa"}},{"name":"run_command","args":{"CommandLine":"curl -H 'Authorization: ` + fakeBearer + `' https://example.invalid"}}]}`,
		`{"step_index":3,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\n` + fakePEM + `\nPRIVATE_KEY_BODY"}`,
		`{"step_index":4,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nfailed talking to ` + fakeIP + ` with password=supersecret99"}`,
	}
	createAntigravityFixture(t, agRoot, "cid-priv", projDir, lines)

	card, err := Capture(context.Background(), CaptureOptions{
		CWD:            projDir,
		Host:           HostAntigravity,
		AntigravityDir: agRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{fakeSk, fakeGh, fakeAWS, fakeBearer, fakeIP, fakeSSH, "hidden note", "PRIVATE_KEY_BODY", "supersecret99", ".env", "id_rsa"} {
		if strings.Contains(card.Rendered, forbidden) {
			t.Errorf("sensitive token %q leaked into rendered card!\n--- CARD ---\n%s", forbidden, card.Rendered)
		}
	}
	if card.RedactedCount == 0 {
		t.Errorf("expected RedactedCount > 0")
	}
	if card.SkippedSensitive < 2 {
		t.Errorf("expected SkippedSensitive >= 2 (for .env and ~/.ssh/id_rsa), got %d", card.SkippedSensitive)
	}
	if memorypolicy.ContainsSecret(card.Rendered) {
		t.Errorf("rendered card still failed memorypolicy.ContainsSecret:\n%s", card.Rendered)
	}
}

func TestCaptureNonGitGracefulDowngrade(t *testing.T) {
	plainDir := t.TempDir()
	card, err := Capture(context.Background(), CaptureOptions{
		CWD:               plainDir,
		Host:              HostAuto,
		AntigravityDir:    t.TempDir(),
		DSHSessionsDir:    t.TempDir(),
		ClaudeProjectsDir: t.TempDir(),
		CodexSessionsDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("non-git + no-session should gracefully downgrade, got error: %v", err)
	}
	if card.Git == nil || card.Git.Available {
		t.Fatalf("expected Git.Available=false, got %+v", card.Git)
	}
	if !strings.HasPrefix(card.SectionStatus["git"], "NOT READ:") {
		t.Fatalf("expected git section NOT READ, got %q", card.SectionStatus["git"])
	}
	if !strings.HasPrefix(card.SectionStatus["goal"], "NOT READ:") {
		t.Fatalf("expected goal section NOT READ, got %q", card.SectionStatus["goal"])
	}
	if !strings.Contains(card.Rendered, "NOT READ: not a git repository") {
		t.Fatalf("rendered card missing explicit NOT READ marker:\n%s", card.Rendered)
	}
}

func TestCaptureAndSaveSingleSlotAndFormalProtection(t *testing.T) {
	projDir := t.TempDir()
	dataDir := t.TempDir()
	agRoot := t.TempDir()

	s, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	// 1. Write a formal work_checkpoint first.
	formalCP := opsstore.Checkpoint{
		Checkpoint: worklog.Checkpoint{
			Goal:    "Formal milestone goal",
			Summary: "Formal verified progress",
			Next:    []string{"Keep formal intact"},
			Details: "Formal details must never be overwritten by work capture",
		},
		Status: "active",
	}
	formalSnap, err := s.Save(projDir, "main-task", 0, formalCP)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Capture & save twice on the SAME lane with timestamps AFTER formal checkpoint.
	createAntigravityFixture(t, agRoot, "cid-slot", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"First snapshot capture"}`,
	})
	t1 := time.Now().UTC().Add(2 * time.Second)
	_, saved1, err := CaptureAndSave(context.Background(), s, CaptureOptions{
		CWD:            projDir,
		Host:           HostAntigravity,
		Lane:           "main-task",
		AntigravityDir: agRoot,
		Now:            func() time.Time { return t1 },
	})
	if err != nil {
		t.Fatal(err)
	}

	createAntigravityFixture(t, agRoot, "cid-slot", projDir, []string{
		`{"step_index":1,"type":"USER_INPUT","content":"Second snapshot overwrite in place"}`,
	})
	t2 := t1.Add(5 * time.Second)
	_, saved2, err := CaptureAndSave(context.Background(), s, CaptureOptions{
		CWD:            projDir,
		Host:           HostAntigravity,
		Lane:           "main-task",
		AntigravityDir: agRoot,
		Now:            func() time.Time { return t2 },
	})
	if err != nil {
		t.Fatal(err)
	}
	if saved1.SlotKey != saved2.SlotKey {
		t.Fatalf("expected identical slot key for in-place overwrite, got %q vs %q", saved1.SlotKey, saved2.SlotKey)
	}

	// Verify only 1 row exists in deterministic_snapshots for this workspace+slot.
	dbCheck, err := sql.Open("sqlite", filepath.Join(dataDir, "operations.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dbCheck.Close()
	var rowCount int
	if err := dbCheck.QueryRow("SELECT count(*) FROM deterministic_snapshots").Scan(&rowCount); err != nil {
		t.Fatal(err)
	}
	if rowCount != 1 {
		t.Fatalf("expected single-slot overwrite (1 row), got %d rows", rowCount)
	}

	// 3. Verify formal checkpoint was NEVER overwritten, AND work_read attaches the newer safety net.
	readSnap, err := s.Read(projDir, "main-task", 0)
	if err != nil {
		t.Fatal(err)
	}
	if readSnap.Generation != formalSnap.Generation || readSnap.Checkpoint.Goal != formalCP.Goal || readSnap.Checkpoint.Details != formalCP.Details {
		t.Fatalf("formal checkpoint was mutated! got %+v", readSnap)
	}
	if readSnap.DeterministicSnapshot == nil || !readSnap.DeterministicSnapshot.StaleFormal {
		t.Fatalf("expected stale formal checkpoint to attach deterministic_snapshot, got %+v", readSnap.DeterministicSnapshot)
	}
	if !strings.Contains(readSnap.DeterministicSnapshot.Card, "Second snapshot overwrite in place") {
		t.Fatalf("expected latest overwritten snapshot card, got:\n%s", readSnap.DeterministicSnapshot.Card)
	}
	for _, mode := range []string{"l0", "l1", "l2"} {
		body, err := opsstore.EncodeSnapshot(readSnap, mode)
		if err != nil {
			t.Fatalf("EncodeSnapshot(%s) with attached safety net failed: %v", mode, err)
		}
		if mode == "l1" && !strings.Contains(string(body), "deterministic_snapshot") {
			t.Fatalf("L1 missing deterministic_snapshot hint: %s", string(body))
		}
	}

	// 4. Write a newer formal checkpoint (generation=2) -> deterministic_snapshot is now older, so Read omits it.
	formalCP.Summary = "Updated formal checkpoint"
	if _, err := s.Save(projDir, "main-task", 1, formalCP); err != nil {
		t.Fatal(err)
	}
	// Make sure formal updated_at is after t2 by re-checking with an older snapshot time.
	_, _, err = CaptureAndSave(context.Background(), s, CaptureOptions{
		CWD:            projDir,
		Host:           HostAntigravity,
		Lane:           "main-task",
		AntigravityDir: agRoot,
		Now:            func() time.Time { return time.Now().UTC().Add(-1 * time.Hour) },
	})
	if err != nil {
		t.Fatal(err)
	}
	freshFormal, err := s.Read(projDir, "main-task", 0)
	if err != nil {
		t.Fatal(err)
	}
	if freshFormal.Generation != 2 || freshFormal.DeterministicSnapshot != nil {
		t.Fatalf("expected fresh formal checkpoint to omit older deterministic_snapshot, got gen=%d ds=%+v", freshFormal.Generation, freshFormal.DeterministicSnapshot)
	}

	// 5. Missing formal checkpoint on a new lane -> Read cleanly surfaces deterministic_snapshot!
	_, _, err = CaptureAndSave(context.Background(), s, CaptureOptions{
		CWD:            projDir,
		Host:           HostAntigravity,
		Lane:           "fallback-lane",
		AntigravityDir: agRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	fallbackSnap, err := s.Read(projDir, "fallback-lane", 0)
	if err != nil {
		t.Fatalf("expected fallback-lane Read to return deterministic_snapshot, got err: %v", err)
	}
	if fallbackSnap.Kind != opsstore.KindDeterministicSnapshot || fallbackSnap.Generation != 0 {
		t.Fatalf("unexpected fallback snapshot header: kind=%q gen=%d", fallbackSnap.Kind, fallbackSnap.Generation)
	}
	if fallbackSnap.DeterministicSnapshot == nil || !fallbackSnap.DeterministicSnapshot.MissingFormal {
		t.Fatalf("expected MissingFormal=true, got %+v", fallbackSnap.DeterministicSnapshot)
	}
	for _, mode := range []string{"l0", "l1", "l2"} {
		body, err := opsstore.EncodeSnapshot(fallbackSnap, mode)
		if err != nil {
			t.Fatalf("EncodeSnapshot(%s) on fallback snapshot failed: %v", mode, err)
		}
		if !strings.Contains(string(body), "deterministic_snapshot") {
			t.Fatalf("mode %s missing deterministic_snapshot marker: %s", mode, string(body))
		}
	}
}

func pathToFileURI(p string) string {
	slashed := filepath.ToSlash(filepath.Clean(p))
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return "file://" + slashed
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestFileURIToPathCrossPlatform(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "file:///home/alice/projects/app", want: filepath.FromSlash("/home/alice/projects/app")},
		{in: "file:///C:/Users/alice/app", want: filepath.FromSlash("C:/Users/alice/app")},
		{in: "file://C:/Users/alice/app", want: filepath.FromSlash("C:/Users/alice/app")},
		{in: "file:///c%3A/Users/alice/app", want: filepath.FromSlash("c:/Users/alice/app")},
		{in: "file://localhost/C:/Users/alice/app", want: filepath.FromSlash("C:/Users/alice/app")},
	}
	for _, tc := range cases {
		got := fileURIToPath(tc.in)
		if got != tc.want {
			t.Errorf("fileURIToPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
