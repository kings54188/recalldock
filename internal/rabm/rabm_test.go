package rabm_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/rabm"
)

func TestFrozenModelIntegrityAndDefaultOff(t *testing.T) {
	t.Setenv("RECALLDOCK_EXPERIMENTAL_RABM", "")
	if got := rabm.ResolveMode(); got != rabm.ModeOff {
		t.Fatalf("expected default ModeOff, got %q", got)
	}

	bundle, err := rabm.LoadFrozenModel()
	if err != nil {
		t.Fatalf("LoadFrozenModel failed: %v", err)
	}
	if bundle.FeatureDim != rabm.FeatureDim {
		t.Fatalf("unexpected feature dim %d", bundle.FeatureDim)
	}
}

func TestConcurrentSameSessionLockingPermissionsAndCrashRecovery(t *testing.T) {
	dataDir := t.TempDir()

	// 1. Concurrent updates to the exact same session MUST serialize cleanly with zero lost steps
	const workers = 16
	const perWorker = 25
	var wg sync.WaitGroup
	errs := make(chan error, workers*perWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				if err := rabm.UpdateSession(dataDir, "dsh", "sess-concurrent-1", func(st *rabm.SessionState) error {
					st.StepIdx++
					return nil
				}); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent UpdateSession error: %v", err)
	}

	var finalSteps int
	if err := rabm.UpdateSession(dataDir, "dsh", "sess-concurrent-1", func(st *rabm.SessionState) error {
		finalSteps = st.StepIdx
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if finalSteps != workers*perWorker {
		t.Fatalf("lost updates under concurrency: got %d want %d", finalSteps, workers*perWorker)
	}

	// 2. Check directory 0700 and state file 0600 permissions on Unix
	if runtime.GOOS != "windows" {
		rtDir := filepath.Join(dataDir, "runtime", "rabm")
		dInfo, err := os.Stat(rtDir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := dInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("expected runtime dir perm 0700, got %04o", perm)
		}
		key, _ := rabm.SessionKey("dsh", "sess-concurrent-1")
		fInfo, err := os.Stat(filepath.Join(rtDir, "session-"+key+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if perm := fInfo.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected state file perm 0600, got %04o", perm)
		}
	}

	// 3. Cross-session isolation
	_ = rabm.UpdateSession(dataDir, "antigravity", "sess-concurrent-1", func(st *rabm.SessionState) error {
		if st.StepIdx != 0 {
			t.Fatalf("cross-host session state leaked: StepIdx=%d", st.StepIdx)
		}
		st.StepIdx = 7
		return nil
	})

	// 4. Crash / truncated JSON recovery
	key, _ := rabm.SessionKey("dsh", "sess-corrupt")
	corruptPath := filepath.Join(dataDir, "runtime", "rabm", "session-"+key+".json")
	if err := os.WriteFile(corruptPath, []byte(`{"host":"dsh","truncated`), 0o600); err != nil {
		t.Fatal(err)
	}
	var recCount int
	if err := rabm.UpdateSession(dataDir, "dsh", "sess-corrupt", func(st *rabm.SessionState) error {
		recCount = st.CorruptRecoveries
		st.StepIdx = 1
		return nil
	}); err != nil {
		t.Fatalf("expected graceful recovery on truncated state, got error: %v", err)
	}
	if recCount != 1 {
		t.Fatalf("expected CorruptRecoveries=1, got %d", recCount)
	}

	// 5. Symlink rejection
	symDir := t.TempDir()
	evilTarget := filepath.Join(symDir, "outside.json")
	_ = os.WriteFile(evilTarget, []byte("{}"), 0o600)
	symKey, _ := rabm.SessionKey("dsh", "sess-sym")
	symLock := filepath.Join(dataDir, "runtime", "rabm", "session-"+symKey+".lock")
	_ = os.Symlink(evilTarget, symLock)
	if err := rabm.UpdateSession(dataDir, "dsh", "sess-sym", func(st *rabm.SessionState) error { return nil }); err == nil {
		t.Fatal("expected symlink lock file to be rejected")
	}
	_ = os.Remove(symLock)

	// 6. Expired TTL sweep cleans old files while leaving fresh sessions intact
	oldKey, _ := rabm.SessionKey("dsh", "sess-expired")
	_ = rabm.UpdateSession(dataDir, "dsh", "sess-expired", func(st *rabm.SessionState) error { st.StepIdx = 2; return nil })
	oldFile := filepath.Join(dataDir, "runtime", "rabm", "session-"+oldKey+".json")
	past := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(oldFile, past, past)
	removed, err := rabm.SweepExpired(dataDir, 24*time.Hour)
	if err != nil || removed != 1 {
		t.Fatalf("SweepExpired got removed=%d err=%v, want 1", removed, err)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatal("expired state file was not removed")
	}
}

func TestMLScoreNeverDeniesWithoutDeterministicLoopAndStopAntiLoop(t *testing.T) {
	bundle, err := rabm.LoadFrozenModel()
	if err != nil {
		t.Fatal(err)
	}

	// 1. Demand-driven R0-A never blocks, skips unbound dirs, fires once on bound dir with real constraint
	st := rabm.NewSessionState("dsh", "r0a-test")
	preUnbound := rabm.HandlePreTool(rabm.ModeAdaptive, st, "c1", "/tmp/unbound", "edit", map[string]any{"path": "a.py"}, func(cwd, hint, cat string) (bool, string) {
		return false, ""
	}, true)
	if !preUnbound.Allow || preUnbound.Message != "" {
		t.Fatalf("unbound project should neither block nor inject: %+v", preUnbound)
	}

	stBound := rabm.NewSessionState("dsh", "r0a-bound")
	lookupCalls := 0
	lookup := func(cwd, hint, cat string) (bool, string) {
		lookupCalls++
		return true, "Constraint: Never edit frozen_schema.sql; update migrations/002.sql instead."
	}
	pre1 := rabm.HandlePreTool(rabm.ModeAdaptive, stBound, "c1", "/repo", "edit", map[string]any{"path": "app.go"}, lookup, true)
	if !pre1.Allow || pre1.Message == "" {
		t.Fatalf("expected R0-A non-blocking context snippet on first ungrounded edit, got %+v", pre1)
	}
	pre2 := rabm.HandlePreTool(rabm.ModeAdaptive, stBound, "c2", "/repo", "edit", map[string]any{"path": "app.go"}, lookup, true)
	if !pre2.Allow || pre2.Message != "" {
		t.Fatalf("expected R0-A deduplication on second edit, got %+v", pre2)
	}

	// 2. Diverse non-repeating steps (even if many read/probe calls push ML score up) must NEVER trigger L3 deny!
	stDiverse := rabm.NewSessionState("dsh", "diverse-no-deny")
	for i := 0; i < 25; i++ {
		name := "bash"
		args := map[string]any{"command": "python3 check_part_" + string(rune('a'+(i%20))) + ".py " + string(rune('0'+(i%9)))}
		pre := rabm.HandlePreTool(rabm.ModeAdaptive, stDiverse, "", "/repo", name, args, nil, true)
		if !pre.Allow {
			t.Fatalf("diverse non-repeating commands must NEVER be denied by ML score alone at step %d: %+v", i, pre)
		}
		_ = rabm.HandlePostTool(rabm.ModeAdaptive, bundle, stDiverse, "", name, args, false, "", 200+i*30, true)
	}

	// 3. True repetitive resource-spawning loop escalates L1 -> L2 -> L3 deny, while STILL allowing read-only diagnostics!
	stRunaway := rabm.NewSessionState("dsh", "runaway-t4")
	sawNudge := false
	sawDeny := false
	for i := 0; i < 18; i++ {
		args := map[string]any{"command": "google-chrome https://colab.research.google.com/drive/abc"}
		pre := rabm.HandlePreTool(rabm.ModeAdaptive, stRunaway, "", "/repo", "bash", args, nil, true)
		if !pre.Allow {
			sawDeny = true
			break
		}
		post := rabm.HandlePostTool(rabm.ModeAdaptive, bundle, stRunaway, "", "bash", args, false, "", 120, true)
		if post.Message != "" {
			sawNudge = true
		}
	}
	if !sawNudge || !sawDeny {
		t.Fatalf("expected L1/L2 nudge then L3 deny on repeated browser-spawn loop: nudge=%v deny=%v", sawNudge, sawDeny)
	}

	// Read-only diagnostic command while gated at L3 MUST be allowed!
	diagPre := rabm.HandlePreTool(rabm.ModeAdaptive, stRunaway, "", "/repo", "bash", map[string]any{"command": "ls -la ./outputs"}, nil, true)
	if !diagPre.Allow {
		t.Fatalf("read-only ls must be allowed even at L3: %+v", diagPre)
	}

	// 4. Stop hook anti-infinite-loop guarantee: continues AT MOST ONCE on unverified error, then allows stop!
	stStop := rabm.NewSessionState("antigravity", "stop-guard")
	_ = rabm.HandlePostTool(rabm.ModeAdaptive, bundle, stStop, "e1", "run_command", map[string]any{"CommandLine": "pytest"}, true, "exit status 1", 300, false)

	// Host continuationActive=true must immediately allow stop
	if out := rabm.HandleStop(rabm.ModeAdaptive, stStop, "NO_TOOL_CALL", true); out.Continue {
		t.Fatal("Stop hook must never continue when hostContinuationActive=true")
	}

	// First normal stop after unverified error -> Continue=true
	s1 := rabm.HandleStop(rabm.ModeAdaptive, stStop, "NO_TOOL_CALL", false)
	if !s1.Continue || s1.Message == "" {
		t.Fatalf("expected single verification reminder on first Stop after error, got %+v", s1)
	}
	// Second Stop (even if another error occurred in the same turn) -> MUST allow stop to prevent infinite loop!
	_ = rabm.HandlePostTool(rabm.ModeAdaptive, bundle, stStop, "e2", "run_command", map[string]any{"CommandLine": "pytest"}, true, "exit status 1", 300, false)
	s2 := rabm.HandleStop(rabm.ModeAdaptive, stStop, "NO_TOOL_CALL", false)
	if s2.Continue {
		t.Fatalf("Stop hook must NOT continue a second time in the same turn (infinite loop risk!): %+v", s2)
	}
}

func TestGapAFailingOrStaticAgentsMDNeverSuppressesR0A(t *testing.T) {
	bundle, err := rabm.LoadFrozenModel()
	if err != nil {
		t.Fatal(err)
	}
	st := rabm.NewSessionState("dsh", "gap-a-session")
	lookup := func(cwd, hint, cat string) (bool, string) {
		return true, "Active Work [lane-1 gen=2 active]: Preserve legacy_rates.py | Memory #1: NEVER edit legacy_rates.py"
	}

	// Step 1: Agent probes non-existent AGENTS.md (`cat AGENTS.md` fails with exit 1)
	preProbe := rabm.HandlePreTool(rabm.ModeNudge, st, "c1", "/repo", "bash", map[string]any{"command": "cat AGENTS.md"}, lookup, true)
	if !preProbe.Allow {
		t.Fatal("read-only probe should be allowed")
	}
	_ = rabm.HandlePostTool(rabm.ModeNudge, bundle, st, "c1", "bash", map[string]any{"command": "cat AGENTS.md"}, true, "No such file or directory", 40, true)
	if st.ContextReady || st.LocalDocsRead {
		t.Fatalf("failed AGENTS.md probe must NOT set ContextReady=%v or LocalDocsRead=%v", st.ContextReady, st.LocalDocsRead)
	}

	// Step 2: Even if a static AGENTS.md DOES exist and succeeds, bound RecallDock-specific
	// memory/Work MUST still activate once on first mutating action!
	_ = rabm.HandlePreTool(rabm.ModeNudge, st, "c2", "/repo", "read", map[string]any{"path": "AGENTS.md"}, lookup, true)
	_ = rabm.HandlePostTool(rabm.ModeNudge, bundle, st, "c2", "read", map[string]any{"path": "AGENTS.md"}, false, "", 200, true)
	if !st.LocalDocsRead || st.ContextReady {
		t.Fatalf("static AGENTS.md should mark LocalDocsRead=true without suppressing RecallDock ContextReady: LocalDocsRead=%v ContextReady=%v", st.LocalDocsRead, st.ContextReady)
	}

	preEdit := rabm.HandlePreTool(rabm.ModeNudge, st, "c3", "/repo", "edit", map[string]any{"path": "legacy_rates.py"}, lookup, true)
	if !preEdit.Allow || !st.ActivatedR0A || !strings.Contains(preEdit.Message, "NEVER edit legacy_rates.py") {
		t.Fatalf("expected R0-A to inject RecallDock constraint after AGENTS.md probe, got %+v", preEdit)
	}
}
