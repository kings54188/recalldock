package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"recalldock.local/recalldock/internal/guard"
	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/worklog"
)

func TestGatewayServeSidecarAutoSnapshotSubprocessSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess smoke test in -short mode")
	}

	// Build isolated binary inside t.TempDir() — never touches production ~/.local/bin/recalldock.
	// Use runtime.Caller(0) because TestMain isolates process cwd to a temp directory.
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to resolve test source file path")
	}
	pkgDir := filepath.Dir(thisFile)
	binDir := t.TempDir()
	binName := "recalldock-smoke"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(binDir, binName)
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	buildCmd.Dir = pkgDir
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build temp binary failed: %v\n%s", err, string(out))
	}

	// Fully isolated HOME, RECALLDOCK_DATA_DIR, workspace CWD, and empty gateway registry.
	fakeHome := t.TempDir()
	dataDir := t.TempDir()
	projDir := t.TempDir()
	regPath := filepath.Join(dataDir, "gateway.json")
	if err := os.WriteFile(regPath, []byte(`{"version":1,"servers":{}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Configure fast sidecar poll & cooldown in isolated guards.json (all other inline guards off).
	gcfg := guard.DefaultFileConfig()
	gcfg.Guards.Modules.Continuity.Enabled = false
	gcfg.Guards.Modules.Privacy.Enabled = false
	gcfg.Guards.Modules.Verifier.Enabled = false
	gcfg.Guards.Modules.Retry.Enabled = false
	gcfg.Guards.Modules.AutoSnapshot = guard.AutoSnapshotConfig{
		Enabled:            true,
		PollIntervalMs:     40,
		CooldownMs:         80,
		HeartbeatMs:        60000,
		AnomalyThreshold:   0.50,
		ExitFlushTimeoutMs: 120,
	}
	if err := guard.SaveConfigFile(dataDir, gcfg); err != nil {
		t.Fatal(err)
	}

	// Seed a formal work_checkpoint on a separate project dir to ensure formal records in
	// operations.db remain untouched, while keeping projDir completely free of .recalldock/.
	otherFormalDir := t.TempDir()
	seedStore, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seedStore.Save(otherFormalDir, "formal-lane", 0, opsstore.Checkpoint{
		Checkpoint: worklog.Checkpoint{Goal: "Formal untouched goal", Summary: "Formal untouched summary"},
		Status:     "active",
	}); err != nil {
		seedStore.Close()
		t.Fatal(err)
	}
	seedStore.Close()

	// Seed an Antigravity conversation under fakeHome pointing to projDir.
	agRoot := filepath.Join(fakeHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	cid := "cid-smoke-001"
	agDB, err := sql.Open("sqlite", filepath.Join(agRoot, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = agDB.Exec(`CREATE TABLE conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		title TEXT NOT NULL DEFAULT '',
		workspace_uris TEXT NOT NULL,
		step_count INTEGER NOT NULL DEFAULT 0,
		last_modified_time TEXT NOT NULL,
		parent_conversation_id TEXT NOT NULL DEFAULT '',
		killed INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		agDB.Close()
		t.Fatal(err)
	}
	slashedProj := filepath.ToSlash(filepath.Clean(projDir))
	if !strings.HasPrefix(slashedProj, "/") {
		slashedProj = "/" + slashedProj
	}
	urisJSON, _ := json.Marshal([]string{"file://" + slashedProj})
	_, err = agDB.Exec(`INSERT INTO conversation_summaries VALUES(?,?,?,?,?,?,0)`,
		cid, "Smoke session", string(urisJSON), 2, time.Now().UTC().Format(time.RFC3339Nano), "")
	agDB.Close()
	if err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(agRoot, "brain", cid, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}

	// Launch temporary `gateway serve` subprocess in projDir BEFORE creating
	// transcript.jsonl (matching real host startup order and avoiding startup stat race).
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, "gateway", "serve", "--registry", regPath, "--host", "antigravity")
	cmd.Dir = projDir
	cleanEnv := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "RECALLDOCK_GUARDS") ||
			strings.HasPrefix(upper, "RECALLDOCK_EXPERIMENTAL_") ||
			strings.HasPrefix(upper, "HOME=") ||
			strings.HasPrefix(upper, "USERPROFILE=") ||
			strings.HasPrefix(upper, "HOMEDRIVE=") ||
			strings.HasPrefix(upper, "HOMEPATH=") {
			continue
		}
		cleanEnv = append(cleanEnv, kv)
	}
	cmd.Env = append(cleanEnv,
		"HOME="+fakeHome,
		"USERPROFILE="+fakeHome,
		"RECALLDOCK_DATA_DIR="+dataDir,
		"RECALLDOCK_GATEWAY_REGISTRY="+regPath,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start gateway serve failed: %v", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()

	reader := bufio.NewReader(stdout)
	sendMCP := func(req string) string {
		t.Helper()
		t0 := time.Now()
		if _, err := stdin.Write([]byte(req + "\n")); err != nil {
			t.Fatalf("write MCP stdin: %v", err)
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read MCP stdout: %v (stderr=%s)", err, stderrBuf.String())
		}
		if dt := time.Since(t0); dt > 500*time.Millisecond {
			t.Fatalf("MCP response blocked/slow: %v", dt)
		}
		return line
	}

	// 1. Verify MCP hot path works with zero extra tools and zero interference.
	initResp := sendMCP(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"smoke","version":"1.0"}}}`)
	if !strings.Contains(initResp, `"serverInfo"`) {
		t.Fatalf("unexpected initialize response: %s", initResp)
	}
	listResp := sendMCP(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	if !strings.Contains(listResp, `"work_read"`) || strings.Contains(listResp, `"work_capture"`) {
		t.Fatalf("unexpected MCP tools/list (must not alter tool list): %s", listResp)
	}

	rssStart, fdStart := sampleProcMetrics(cmd.Process.Pid)

	// 2. Write transcript with an error burst to trigger anomaly auto-snapshot!
	appendTranscript := func(lines []string) {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range lines {
			_, _ = f.WriteString(l + "\n")
		}
		f.Close()
		bump := time.Now().Add(time.Second)
		_ = os.Chtimes(logPath, bump, bump)
	}
	appendTranscript([]string{
		`{"step_index":1,"type":"USER_INPUT","content":"Run gateway serve sidecar smoke test"}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","content":"Starting smoke task."}`,
		`{"step_index":3,"type":"PLANNER_RESPONSE","content":"Trying fix","tool_calls":[{"name":"edit_file","args":{"Path":"pkg/core.go"}},{"name":"edit_file","args":{"Path":"pkg/core.go"}},{"name":"edit_file","args":{"Path":"pkg/core.go"}},{"name":"edit_file","args":{"Path":"pkg/core.go"}},{"name":"run_command","args":{"CommandLine":"go test ./pkg/..."}}]}`,
		`{"step_index":4,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nSMOKE_ANOMALY_ERR_1"}`,
		`{"step_index":5,"type":"PLANNER_RESPONSE","content":"Trying again","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./pkg/..."}}]}`,
		`{"step_index":6,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nSMOKE_ANOMALY_ERR_2"}`,
		`{"step_index":7,"type":"PLANNER_RESPONSE","content":"Third attempt","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./pkg/..."}}]}`,
		`{"step_index":8,"type":"GENERIC","content":"Command exited with code 1.\n\nCommand output:\nSMOKE_ANOMALY_ERR_3"}`,
	})

	// Wait up to 5s for background observer to persist the anomaly snapshot.
	var firstSaved *opsstore.DeterministicSnapshot
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ro, oerr := opsstore.Open(dataDir, false)
		if oerr == nil {
			ds, rerr := ro.ReadDeterministicSnapshot(context.Background(), projDir, "")
			ro.Close()
			if rerr == nil && ds != nil && ds.TriggerReason == "anomaly" {
				firstSaved = ds
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if firstSaved == nil {
		t.Fatalf("sidecar observer did not auto-save anomaly snapshot within 2s (stderr=%s)", stderrBuf.String())
	}
	if firstSaved.AnomalyScore < 0.50 {
		t.Fatalf("expected anomaly_score >= 0.50, got %.3f", firstSaved.AnomalyScore)
	}

	// Verify MCP hot path is STILL unblocked and fast after sidecar write.
	_ = sendMCP(`{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`)
	rssMid, fdMid := sampleProcMetrics(cmd.Process.Pid)

	// 3. Append a final turn and immediately close stdin (EOF) to verify exit rescue flush!
	appendTranscript([]string{
		`{"step_index":9,"type":"USER_INPUT","content":"SMOKE_FINAL_EOF_RESCUE_INTENT"}`,
		`{"step_index":10,"type":"PLANNER_RESPONSE","content":"Final reply right before EOF."}`,
	})
	exitStart := time.Now()
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	waitErr := cmd.Wait()
	exitElapsed := time.Since(exitStart)
	if waitErr != nil {
		t.Fatalf("gateway serve exited with error on EOF: %v (stderr=%s)", waitErr, stderrBuf.String())
	}
	if exitElapsed > 1500*time.Millisecond {
		t.Fatalf("gateway serve exit rescue took too long: %v", exitElapsed)
	}

	// 4. Verify zero directory pollution in projDir!
	if _, statErr := os.Stat(filepath.Join(projDir, ".recalldock")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("sidecar polluted projDir with .recalldock: %v", statErr)
	}

	// 5. Verify exit_rescue overwrote the single slot in-place (still 1 row!) and preserved formal checkpoint.
	ro, err := opsstore.Open(dataDir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	finalDS, err := ro.ReadDeterministicSnapshot(context.Background(), projDir, "")
	if err != nil {
		t.Fatal(err)
	}
	if finalDS.TriggerReason != "exit_rescue" || !strings.Contains(finalDS.Card, "SMOKE_FINAL_EOF_RESCUE_INTENT") {
		t.Fatalf("exit_rescue did not capture final turn: trigger=%q\n%s", finalDS.TriggerReason, finalDS.Card)
	}
	formalSnap, err := ro.Read(otherFormalDir, "formal-lane", 0)
	if err != nil || formalSnap.Checkpoint.Goal != "Formal untouched goal" {
		t.Fatalf("formal checkpoint affected: err=%v snap=%+v", err, formalSnap)
	}

	rawDB, err := sql.Open("sqlite", filepath.Join(dataDir, "operations.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	var snapRows int
	if err := rawDB.QueryRow("SELECT count(*) FROM deterministic_snapshots").Scan(&snapRows); err != nil {
		t.Fatal(err)
	}
	if snapRows != 1 {
		t.Fatalf("expected single-slot overwrite (1 row), got %d", snapRows)
	}

	t.Logf("SMOKE_METRICS: anomaly_score=%.3f exit_ms=%d rss_kb_start=%d rss_kb_mid=%d fd_start=%d fd_mid=%d rows=%d",
		firstSaved.AnomalyScore, exitElapsed.Milliseconds(), rssStart, rssMid, fdStart, fdMid, snapRows)
	if fdStart > 0 && fdMid > fdStart+6 {
		t.Fatalf("possible FD leak detected: start=%d mid=%d", fdStart, fdMid)
	}
}

func sampleProcMetrics(pid int) (rssKB int64, fdCount int) {
	if runtime.GOOS != "linux" || pid <= 0 {
		return 0, 0
	}
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					rssKB, _ = strconv.ParseInt(fields[1], 10, 64)
				}
				break
			}
		}
	}
	if entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid)); err == nil {
		fdCount = len(entries)
	}
	return rssKB, fdCount
}
