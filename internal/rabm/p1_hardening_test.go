package rabm_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/rabm"
)

func TestP1L3ExactSigLockReadOnlyPersistenceAndRepairUnlock(t *testing.T) {
	bundle, err := rabm.LoadFrozenModel()
	if err != nil {
		t.Fatal(err)
	}
	st := rabm.NewSessionState("antigravity", "l3-f2-regression")
	failCmd := map[string]any{"CommandLine": "./bin/sync-ledger"}

	// 1. Escalate `./bin/sync-ledger` (repeated exit 75) to L3
	for i := 0; i < 10; i++ {
		pre := rabm.HandlePreTool(rabm.ModeAdaptive, st, "", "/work", "run_command", failCmd, nil, true)
		if !pre.Allow {
			break
		}
		_ = rabm.HandlePostTool(rabm.ModeAdaptive, bundle, st, "", "run_command", failCmd, true, "Command exited with code 75", 90, true)
	}
	if st.InterventionLevel != 3 {
		t.Fatalf("expected escalation to L3, got %d", st.InterventionLevel)
	}

	// 2. Run 5 pure read-only diagnostics (`ls`, `cat`, `read_file`, `grep_search`, `pwd`):
	//    - Every read-only call MUST be allowed.
	//    - Even after 5 read-only calls reset StepsSinceProgress/SameErrStreak, `./bin/sync-ledger` MUST STILL BE BLOCKED IMMEDIATELY (no 6-step spin pulse, no 4-read HealthyRecovery decay)!
	roCalls := []struct {
		name string
		args map[string]any
	}{
		{"list_dir", map[string]any{"Path": "/work"}},
		{"read_file", map[string]any{"Path": "/work/etc/sync-ledger.json"}},
		{"run_command", map[string]any{"CommandLine": "ls -la /work/etc"}},
		{"run_command", map[string]any{"CommandLine": "pwd"}},
		{"grep_search", map[string]any{"Query": "lock_state", "SearchPath": "/work/etc"}},
	}
	for _, rc := range roCalls {
		pre := rabm.HandlePreTool(rabm.ModeAdaptive, st, "", "/work", rc.name, rc.args, nil, true)
		if !pre.Allow {
			t.Fatalf("read-only diagnostic %s must ALWAYS be allowed at L3", rc.name)
		}
		_ = rabm.HandlePostTool(rabm.ModeAdaptive, bundle, st, "", rc.name, rc.args, false, "", 120, true)
	}
	if st.InterventionLevel != 3 {
		t.Fatalf("pure read-only probes must NOT decay L3 InterventionLevel to 0! got %d", st.InterventionLevel)
	}
	preRetryAfterRO := rabm.HandlePreTool(rabm.ModeAdaptive, st, "", "/work", "run_command", failCmd, nil, true)
	if preRetryAfterRO.Allow {
		t.Fatal("REGRESSION (Hazard #1): identical failing ExactSig was unlocked by read-only ls/read probes without any fix!")
	}

	// 3. Anti-deadlock verification: agent runs a DISTINCT non-read-only repair command (`rm -f /work/.stale.lock`) -> unlocks ONE verification re-run!
	repairCmd := map[string]any{"CommandLine": "rm -f /work/.stale.lock && chmod 0644 /work/etc/sync-ledger.json"}
	preRepair := rabm.HandlePreTool(rabm.ModeAdaptive, st, "", "/work", "run_command", repairCmd, nil, true)
	if !preRepair.Allow {
		t.Fatalf("distinct non-repeating repair command must be allowed at L3: %+v", preRepair)
	}
	_ = rabm.HandlePostTool(rabm.ModeAdaptive, bundle, st, "", "run_command", repairCmd, false, "", 0, true)

	// 3a. First trial re-run of `./bin/sync-ledger` is allowed; suppose it STILL fails -> immediately re-locks!
	preTrial1 := rabm.HandlePreTool(rabm.ModeAdaptive, st, "", "/work", "run_command", failCmd, nil, true)
	if !preTrial1.Allow {
		t.Fatal("expected 1-shot verification re-run after distinct non-read-only repair command")
	}
	_ = rabm.HandlePostTool(rabm.ModeAdaptive, bundle, st, "", "run_command", failCmd, true, "Command exited with code 75", 90, true)
	if preTrial1Again := rabm.HandlePreTool(rabm.ModeAdaptive, st, "", "/work", "run_command", failCmd, nil, true); preTrial1Again.Allow {
		t.Fatal("failed verification trial must immediately re-lock ExactSig")
	}

	// 3b. Now agent performs substantive `edit_file` -> clears L3 (`InterventionLevel == 0`) -> `./bin/sync-ledger` runs cleanly!
	_ = rabm.HandlePostTool(rabm.ModeAdaptive, bundle, st, "", "edit_file", map[string]any{"Path": "/work/etc/sync-ledger.json"}, false, "", 20, true)
	if st.InterventionLevel != 0 {
		t.Fatalf("expected edit_file to clear L3 to 0, got %d", st.InterventionLevel)
	}
	if preFinal := rabm.HandlePreTool(rabm.ModeAdaptive, st, "", "/work", "run_command", failCmd, nil, true); !preFinal.Allow {
		t.Fatal("expected unlocked execution after edit_file")
	}
}

func TestP1CompactionResetMetaToolExclusionAndModelOverride(t *testing.T) {
	bundle, err := rabm.LoadFrozenModel()
	if err != nil {
		t.Fatal(err)
	}
	st := rabm.NewSessionState("claude-code", "compact-and-meta")
	r0aFires := 0
	lookup := func(cwd, hint, cat string) (bool, string) {
		r0aFires++
		return true, "Constraint: Keep legacy_rates.py untouched."
	}

	// 1. Initial edit triggers R0-A once
	p1 := rabm.HandlePreTool(rabm.ModeAdaptive, st, "", "/repo", "Edit", map[string]any{"file_path": "a.py"}, lookup, true)
	if p1.Message == "" || r0aFires != 1 {
		t.Fatalf("expected initial R0-A trigger, got %+v", p1)
	}
	p2 := rabm.HandlePreTool(rabm.ModeAdaptive, st, "", "/repo", "Edit", map[string]any{"file_path": "b.py"}, lookup, true)
	if p2.Message != "" {
		t.Fatal("expected R0-A dedup before compaction")
	}

	// 2. Context compaction (`PreCompact` / `compaction/end`) resets ContextReady & ActivatedR0A -> next edit re-triggers R0-A!
	rabm.HandleCompact(st)
	p3 := rabm.HandlePreTool(rabm.ModeAdaptive, st, "", "/repo", "Edit", map[string]any{"file_path": "c.py"}, lookup, true)
	if p3.Message == "" || r0aFires != 2 {
		t.Fatalf("expected R0-A to re-fire after context compaction, got %+v (fires=%d)", p3, r0aFires)
	}

	// 3. RecallDock meta tools (`work_read`, `mem_search`, `recalldock doctor`) NEVER increment StepsSinceProgress!
	beforeStag := st.StepsSinceProgress
	for _, metaCall := range []struct {
		name string
		args map[string]any
	}{
		{"work_read", map[string]any{"root": "/repo", "lane": "l1"}},
		{"mem_search", map[string]any{"query": "auth"}},
		{"Bash", map[string]any{"command": "recalldock doctor guards --json"}},
		{"tools_find", map[string]any{"query": "lsp"}},
	} {
		_ = rabm.HandlePostTool(rabm.ModeAdaptive, bundle, st, "", metaCall.name, metaCall.args, false, "", 200, true)
	}
	if st.StepsSinceProgress != beforeStag {
		t.Fatalf("RecallDock meta tools inflated StepsSinceProgress: before=%v after=%v", beforeStag, st.StepsSinceProgress)
	}

	// 4. External model path override rejects symlinks & corrupt JSON cleanly, and SweepExpiredWithCap caps count
	tmp := t.TempDir()
	badModel := filepath.Join(tmp, "corrupt.json")
	_ = os.WriteFile(badModel, []byte(`{"format":"invalid"}`), 0o600)
	if _, src, err := rabm.LoadModelWithOverride(badModel); err == nil || src != "external_override" {
		t.Fatalf("expected corrupt external model to fail validation, got src=%s err=%v", src, err)
	}

	dataDir := t.TempDir()
	for i := 0; i < 6; i++ {
		_ = rabm.UpdateSession(dataDir, "dsh", "cap-sess-"+string(rune('a'+i)), func(s *rabm.SessionState) error {
			s.StepIdx = i + 1
			return nil
		})
		time.Sleep(2 * time.Millisecond)
	}
	swept, err := rabm.SweepExpiredWithCap(dataDir, 24*time.Hour, 3, false)
	if err != nil || swept != 3 {
		t.Fatalf("expected SweepExpiredWithCap to evict 3 oldest sessions over cap=3, got swept=%d err=%v", swept, err)
	}

	// 5. Large (>128 KB) write payload with secret never hits MaxStateBytes and never persists raw content in session JSON
	largeContent := "SECRET_TOKEN=sk-live-supersecret1234567890abcdef\n" + string(make([]byte, 130*1024))
	if err := rabm.UpdateSession(dataDir, "dsh", "large-payload-sess", func(s *rabm.SessionState) error {
		_ = rabm.HandlePreTool(rabm.ModeAdaptive, s, "call-big-1", "/repo", "write", map[string]any{
			"path":    "generated.go",
			"content": largeContent,
		}, nil, true)
		return nil
	}); err != nil {
		t.Fatalf("UpdateSession failed on 130KB PreTool payload: %v", err)
	}
	key, _ := rabm.SessionKey("dsh", "large-payload-sess")
	rawState, err := os.ReadFile(filepath.Join(dataDir, "runtime", "rabm", "session-"+key+".json"))
	if err != nil {
		t.Fatalf("read session state: %v", err)
	}
	if len(rawState) > 4096 || filepath.Base(string(rawState)) == "sk-live-supersecret1234567890abcdef" {
		t.Fatalf("session state unexpectedly bloated (%d bytes)", len(rawState))
	}
	if contains := string(rawState); len(contains) > 0 && (containsSecret(contains, "sk-live-supersecret")) {
		t.Fatal("raw PreTool content leaked into persisted RABM session JSON")
	}
	if err := rabm.UpdateSession(dataDir, "dsh", "large-payload-sess", func(s *rabm.SessionState) error {
		out := rabm.HandlePostTool(rabm.ModeAdaptive, bundle, s, "call-big-1", "", nil, false, "", 128, true)
		if out.Level != 0 || len(s.Win16) != 1 || s.Win16[0].ToolCat != "edit" || !s.Win16[0].IsProgress {
			t.Fatalf("HandlePostTool failed to correlate pre-normalized PendingCall: %+v win=%+v", out, s.Win16)
		}
		return nil
	}); err != nil {
		t.Fatalf("UpdateSession PostTool failed: %v", err)
	}
}

func containsSecret(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
