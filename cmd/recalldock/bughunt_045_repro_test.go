package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"recalldock.local/recalldock/internal/diagnostic"
	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/store"
)

func seedB404Stores(t *testing.T) (store.Config, string, string) {
	t.Helper()
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
	ops, err := opsstore.Open(cfg.DataDir, true)
	if err != nil {
		t.Fatalf("opsstore.Open: %v", err)
	}
	if err := ops.Close(); err != nil {
		t.Fatalf("opsstore.Close: %v", err)
	}
	cfg.RequireExisting = true
	return cfg, filepath.Join(cfg.DataDir, "recalldock.db"), filepath.Join(cfg.DataDir, "operations.db")
}

func TestB404_DoctorReadOnlyRefusesUnsafePermissionsWithoutChmod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	cfg, dbPath, opsPath := seedB404Stores(t)
	if err := os.Chmod(cfg.DataDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(opsPath, 0644); err != nil {
		t.Fatal(err)
	}

	stubExitWithPanic(t)
	withArgs(t, "recalldock", "doctor", "--json")
	stdout, _, recovered := captureOutputAndRecover(t, func() { cmdDoctor(cfg) })
	if recovered != exitCode(1) {
		t.Fatalf("doctor --json on 0755/0644 exit=%v, want 1; stdout=%s", recovered, stdout)
	}
	var report diagnostic.Report
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("doctor --json returned invalid JSON: %v\n%s", err, stdout)
	}
	if report.Status != diagnostic.StatusError {
		t.Fatalf("doctor --json status=%q, want error; stdout=%s", report.Status, stdout)
	}
	if info, err := os.Lstat(cfg.DataDir); err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("doctor silently chmodded data dir: %v %v", info, err)
	}
	if info, err := os.Lstat(dbPath); err != nil || info.Mode().Perm() != 0644 {
		t.Fatalf("doctor silently chmodded recalldock.db: %v %v", info, err)
	}
	if info, err := os.Lstat(opsPath); err != nil || info.Mode().Perm() != 0644 {
		t.Fatalf("doctor silently chmodded operations.db: %v %v", info, err)
	}
}

func TestB404_DoctorDetects0644OperationsDB(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	cfg, dbPath, opsPath := seedB404Stores(t)
	if err := os.Chmod(cfg.DataDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(opsPath, 0644); err != nil {
		t.Fatal(err)
	}

	stubExitWithPanic(t)
	withArgs(t, "recalldock", "doctor", "--json")
	stdout, _, recovered := captureOutputAndRecover(t, func() { cmdDoctor(cfg) })
	if recovered != exitCode(1) {
		t.Fatalf("doctor --json with 0644 operations.db exit=%v, want 1; stdout=%s", recovered, stdout)
	}
	var report diagnostic.Report
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("doctor --json invalid JSON: %v\n%s", err, stdout)
	}
	if report.Status != diagnostic.StatusError || report.Summary.Errors < 1 {
		t.Fatalf("expected error status for 0644 operations.db, got %+v", report)
	}
	if !strings.Contains(stdout, "operations.db") || !strings.Contains(stdout, "0644") {
		t.Fatalf("doctor output missing operations.db 0644 detail: %s", stdout)
	}
	if info, err := os.Lstat(opsPath); err != nil || info.Mode().Perm() != 0644 {
		t.Fatalf("doctor modified operations.db permissions: %v %v", info, err)
	}
}

func TestB404_DoctorGuardsReports0644OperationsDB(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	cfg, _, opsPath := seedB404Stores(t)
	if err := os.Chmod(opsPath, 0644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"without_root", []string{"recalldock", "doctor", "guards", "--json"}},
		{"with_root", []string{"recalldock", "doctor", "guards", "--json", "--root", root, "--lane", "main"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubExitWithPanic(t)
			withArgs(t, tc.args...)
			stdout, _, recovered := captureOutputAndRecover(t, func() { cmdDoctor(cfg) })
			if recovered != exitCode(1) {
				t.Fatalf("doctor guards exit=%v, want 1; stdout=%s", recovered, stdout)
			}
			var rep GuardsDoctorReport
			if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
				t.Fatalf("invalid JSON: %v\n%s", err, stdout)
			}
			if rep.Status != "error" || !strings.Contains(stdout, "0644") {
				t.Fatalf("expected error status mentioning 0644, got %+v\n%s", rep, stdout)
			}
			if info, err := os.Lstat(opsPath); err != nil || info.Mode().Perm() != 0644 {
				t.Fatalf("doctor guards modified operations.db permissions: %v %v", info, err)
			}
		})
	}
}

func TestB404_DoctorHealthy0700And0600SucceedsReadOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	cfg, _, _ := seedB404Stores(t)
	stubExitWithPanic(t)
	withArgs(t, "recalldock", "doctor", "--json")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdDoctor(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("healthy doctor failed: exit=%v stderr=%q stdout=%s", recovered, stderr, stdout)
	}
	var report diagnostic.Report
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, stdout)
	}
	if report.Status != diagnostic.StatusOK || report.Summary.Errors != 0 {
		t.Fatalf("expected healthy ok status, got %+v", report)
	}
}

func TestB406_SetupLocalRollbackFailureMessage(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux setup wrapper test")
	}
	// Build a minimal fake packaged layout with a failing tools/install-local.py?
	// Instead, directly verify the helper that selects install vs rollback error wording.
	err := formatLocalSetupError([]string{"--rollback", "--backup", "/tmp/nonexistent"}, os.ErrInvalid)
	if err == nil || !strings.Contains(err.Error(), "local rollback did not complete") || strings.Contains(err.Error(), "local install did not complete") {
		t.Fatalf("rollback wrapper error=%v, want 'local rollback did not complete'", err)
	}
	installErr := formatLocalSetupError([]string{"--apply"}, os.ErrInvalid)
	if installErr == nil || !strings.Contains(installErr.Error(), "local install did not complete") {
		t.Fatalf("install wrapper error=%v, want 'local install did not complete'", installErr)
	}
}

func TestB404_ReadOnlyCommandsRefuseUnsafePermissionsWithoutChmod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	cfg, dbPath, opsPath := seedB404Stores(t)
	s, err := store.New(store.Config{DataDir: cfg.DataDir, RequireExisting: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("s1", "p1", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddObservation(store.AddObservationParams{
		SessionID: "s1", Project: "p1", Scope: "project", Type: "note",
		Title: "ReadOnly Guard Note", Content: "Guard test body",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	outDir := t.TempDir()
	sampleFile := filepath.Join(outDir, "sample.txt")
	if err := os.WriteFile(sampleFile, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}

	// Set unsafe permissions once and verify none of the read-only commands mutate them.
	if err := os.Chmod(cfg.DataDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(opsPath, 0644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args []string
		fn   func(store.Config)
	}{
		{"ui --read-only", []string{"recalldock", "ui", "--read-only"}, cmdUI},
		{"timeline", []string{"recalldock", "timeline", "1", "--json"}, cmdTimeline},
		{"export", []string{"recalldock", "export", filepath.Join(outDir, "export.json")}, cmdExport},
		{"obsidian-export", []string{"recalldock", "obsidian-export", "--vault", filepath.Join(outDir, "vault")}, cmdObsidianExport},
		{"current", []string{"recalldock", "current", "--json"}, cmdCurrentHandshake},
		{"projects list", []string{"recalldock", "projects", "list", "--json"}, cmdProjectsList},
		{"projects registry", []string{"recalldock", "projects", "registry"}, cmdProjectRegistry},
		{"projects consolidate dry-run", []string{"recalldock", "projects", "consolidate", "--all", "--dry-run"}, cmdProjectsConsolidate},
		{"conflicts list", []string{"recalldock", "conflicts", "list", "--project", "p1"}, cmdConflictsList},
		{"conflicts show", []string{"recalldock", "conflicts", "show", "1"}, cmdConflictsShow},
		{"conflicts stats", []string{"recalldock", "conflicts", "stats", "--project", "p1"}, cmdConflictsStats},
		{"conflicts scan dry-run", []string{"recalldock", "conflicts", "scan", "--project", "p1"}, cmdConflictsScan},
		{"conflicts deferred", []string{"recalldock", "conflicts", "deferred"}, cmdConflictsDeferred},
		{"candidates list", []string{"recalldock", "candidates", "list", "--all", "--json"}, cmdCandidates},
		{"review list", []string{"recalldock", "review", "list", "--all", "--json"}, cmdReview},
		{"review dependencies", []string{"recalldock", "review", "dependencies", "--all", "--json"}, cmdReview},
		{"review resource-dependencies", []string{"recalldock", "review", "resource-dependencies", "--all", "--json"}, cmdReview},
		{"memory show", []string{"recalldock", "memory", "show", "1"}, cmdMemory},
		{"memory sources", []string{"recalldock", "memory", "sources", "1", "--json"}, cmdMemorySources},
		{"memory similar", []string{"recalldock", "memory", "similar", "--project", "p1", "--json"}, cmdMemorySimilar},
		{"memory archived", []string{"recalldock", "memory", "archived", "--project", "p1"}, cmdMemoryLifecycle},
		{"memory cooldown dry-run", []string{"recalldock", "memory", "cooldown", "--all", "--dry-run"}, cmdMemoryCooldown},
		{"resources check", []string{"recalldock", "resources", "check", "--file", sampleFile, "--project", "p1"}, cmdResourcesCheck},
		{"cloud upgrade doctor", []string{"recalldock", "cloud", "upgrade", "doctor", "--project", "p1"}, cmdCloudUpgradeDoctor},
		{"cloud upgrade status", []string{"recalldock", "cloud", "upgrade", "status", "--project", "p1"}, cmdCloudUpgradeStatus},
		{"cloud upgrade repair dry-run", []string{"recalldock", "cloud", "upgrade", "repair", "--project", "p1", "--dry-run"}, cmdCloudUpgradeRepair},
		{"backup", []string{"recalldock", "backup", "--json"}, cmdBackup},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubExitWithPanic(t)
			withArgs(t, tc.args...)
			stdout, stderr, recovered := captureOutputAndRecover(t, func() { tc.fn(cfg) })
			if recovered != exitCode(1) {
				t.Fatalf("%s on 0755/0644 exit=%v, want 1; stdout=%q stderr=%q", tc.name, recovered, stdout, stderr)
			}
			if !strings.Contains(stderr+stdout, "unsafe permissions") {
				t.Fatalf("%s did not report unsafe permissions: stdout=%q stderr=%q", tc.name, stdout, stderr)
			}
			if info, err := os.Lstat(cfg.DataDir); err != nil || info.Mode().Perm() != 0755 {
				t.Fatalf("%s silently chmodded data dir: %v %v", tc.name, info, err)
			}
			if info, err := os.Lstat(dbPath); err != nil || info.Mode().Perm() != 0644 {
				t.Fatalf("%s silently chmodded recalldock.db: %v %v", tc.name, info, err)
			}
			if info, err := os.Lstat(opsPath); err != nil || info.Mode().Perm() != 0644 {
				t.Fatalf("%s silently chmodded operations.db: %v %v", tc.name, info, err)
			}
		})
	}

	// Tighten permissions and verify read-only backup (VACUUM INTO on mode=ro) succeeds.
	if err := os.Chmod(cfg.DataDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(opsPath, 0600); err != nil {
		t.Fatal(err)
	}
	stubExitWithPanic(t)
	withArgs(t, "recalldock", "backup", "--json")
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdBackup(cfg) })
	if recovered != nil {
		t.Fatalf("healthy backup --json failed: exit=%v stdout=%q stderr=%q", recovered, stdout, stderr)
	}
	if !strings.Contains(stdout, `"sha256"`) {
		t.Fatalf("healthy backup --json unexpected output: %s", stdout)
	}
}

func TestB404_DoctorGuardsChecksDataDirWithoutOperationsDB(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// No operations.db exists; only recalldock.db exists inside a 0755 data dir.
	if err := os.Chmod(cfg.DataDir, 0755); err != nil {
		t.Fatal(err)
	}

	stubExitWithPanic(t)
	withArgs(t, "recalldock", "doctor", "guards", "--json")
	stdout, _, recovered := captureOutputAndRecover(t, func() { cmdDoctor(cfg) })
	if recovered != exitCode(1) {
		t.Fatalf("doctor guards --json on 0755 data dir without operations.db exit=%v, want 1; stdout=%s", recovered, stdout)
	}
	var rep GuardsDoctorReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, stdout)
	}
	if rep.Status != "error" || !strings.Contains(stdout, "0755") {
		t.Fatalf("expected error status mentioning 0755, got %+v\n%s", rep, stdout)
	}
	if info, err := os.Lstat(cfg.DataDir); err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("doctor guards modified data dir permissions: %v %v", info, err)
	}
}

func TestB404_ProjectsActivateSucceedsOnHealthyStore(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	proj, err := s.CreateRegisteredProject("regproj")
	if err != nil {
		t.Fatalf("CreateRegisteredProject: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
	cfg.RequireExisting = true

	stubExitWithPanic(t)
	withArgs(t, "recalldock", "projects", "activate", proj.ID)
	stdout, stderr, recovered := captureOutputAndRecover(t, func() { cmdProjectRegistry(cfg) })
	if recovered != nil || stderr != "" {
		t.Fatalf("projects activate on healthy store failed: exit=%v stderr=%q stdout=%s", recovered, stderr, stdout)
	}
	var activated store.ProjectActivation
	if err := json.Unmarshal([]byte(stdout), &activated); err != nil {
		t.Fatalf("projects activate returned invalid JSON: %v\n%s", err, stdout)
	}
	if activated.ReadBudgetID == "" {
		t.Fatalf("projects activate returned empty read_budget_id: %+v", activated)
	}
	if activated.ProjectID != proj.ID {
		t.Fatalf("projects activate project_id=%q, want %q", activated.ProjectID, proj.ID)
	}

	// Verify read-only `projects budget <budget_id>` can read the persisted budget back.
	withArgs(t, "recalldock", "projects", "budget", activated.ReadBudgetID)
	bStdout, bStderr, bRecovered := captureOutputAndRecover(t, func() { cmdProjectRegistry(cfg) })
	if bRecovered != nil || bStderr != "" {
		t.Fatalf("projects budget after activate failed: exit=%v stderr=%q stdout=%s", bRecovered, bStderr, bStdout)
	}
	if !strings.Contains(bStdout, activated.ReadBudgetID) {
		t.Fatalf("projects budget output missing read_budget_id %q: %s", activated.ReadBudgetID, bStdout)
	}
}
