package opsstore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/worklog"
)

func TestOpenPhase1DeterministicSnapshotsMigration(t *testing.T) {
	dir := t.TempDir()
	root := t.TempDir()
	dbPath := filepath.Join(dir, "operations.db")

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Seed a schema v2 operations.db with a Phase 1 deterministic_snapshots table
	// (missing root, anomaly_score, and trigger_reason columns).
	baseSchema := strings.TrimSuffix(schema, deterministicSnapshotsDDL)
	phase1SnapDDL := `
CREATE TABLE deterministic_snapshots (
 workspace TEXT NOT NULL,
 slot_key TEXT NOT NULL,
 kind TEXT NOT NULL DEFAULT 'deterministic_snapshot',
 lane TEXT NOT NULL DEFAULT '',
 host TEXT NOT NULL DEFAULT '',
 host_session_id TEXT NOT NULL DEFAULT '',
 session_path TEXT NOT NULL DEFAULT '',
 goal TEXT NOT NULL DEFAULT '',
 summary TEXT NOT NULL DEFAULT '',
 card TEXT NOT NULL,
 char_count INTEGER NOT NULL DEFAULT 0,
 truncated INTEGER NOT NULL DEFAULT 0,
 redacted_count INTEGER NOT NULL DEFAULT 0,
 section_status TEXT NOT NULL DEFAULT '{}',
 captured_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 PRIMARY KEY(workspace, slot_key)
);`
	for _, stmt := range []string{
		"PRAGMA journal_mode=WAL",
		baseSchema,
		phase1SnapDDL,
		"INSERT INTO ops_metadata(key,value) VALUES ('kind','operations'),('schema_version','2'),('store_id','ops-phase1test')",
		"INSERT INTO deterministic_snapshots(workspace,slot_key,kind,lane,host,goal,summary,card,char_count,captured_at,updated_at) VALUES ('ws-p1','lane:p1','deterministic_snapshot','p1','codex','p1 goal','p1 summary','p1 card',7,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')",
	} {
		if _, err := raw.Exec(stmt); err != nil {
			raw.Close()
			t.Fatalf("seed phase1 db (%s): %v", stmt[:min(40, len(stmt))], err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0600); err != nil {
		t.Fatal(err)
	}

	// Read-only open must succeed without mutating schema.
	ro, err := Open(dir, false)
	if err != nil {
		t.Fatalf("readonly open phase1 db: %v", err)
	}
	var phase2Cols int
	if err := ro.db.QueryRow("SELECT count(*) FROM pragma_table_info('deterministic_snapshots') WHERE name IN ('root','anomaly_score','trigger_reason')").Scan(&phase2Cols); err != nil {
		ro.Close()
		t.Fatal(err)
	}
	if phase2Cols != 0 {
		ro.Close()
		t.Fatalf("readonly open unexpectedly migrated phase2 columns: got %d", phase2Cols)
	}
	ready, err := ro.isCurrentWriteReady(time.Now().Add(time.Second))
	if err != nil || ready {
		ro.Close()
		t.Fatalf("expected phase1 db not write-ready before migration, got ready=%v err=%v", ready, err)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}

	// Writable open must migrate Phase 1 table to Phase 2 while preserving existing rows.
	rw, err := Open(dir, true)
	if err != nil {
		t.Fatalf("writable open phase1 db: %v", err)
	}
	defer rw.Close()
	if rw.ID != "ops-phase1test" {
		t.Fatalf("store ID changed across migration: got %q", rw.ID)
	}
	if err := rw.db.QueryRow("SELECT count(*) FROM pragma_table_info('deterministic_snapshots') WHERE name IN ('root','anomaly_score','trigger_reason')").Scan(&phase2Cols); err != nil {
		t.Fatal(err)
	}
	if phase2Cols != 3 {
		t.Fatalf("expected 3 phase2 columns after migration, got %d", phase2Cols)
	}
	ready, err = rw.isCurrentWriteReady(time.Now().Add(time.Second))
	if err != nil || !ready {
		t.Fatalf("expected migrated db write-ready, got ready=%v err=%v", ready, err)
	}
	var preservedCard string
	if err := rw.db.QueryRow("SELECT card FROM deterministic_snapshots WHERE workspace='ws-p1' AND slot_key='lane:p1'").Scan(&preservedCard); err != nil || preservedCard != "p1 card" {
		t.Fatalf("phase1 row not preserved: card=%q err=%v", preservedCard, err)
	}

	// Post-migration write and read with Phase 2 fields must work cleanly.
	if _, err := rw.SaveDeterministicSnapshotWithOptions(context.Background(), root, DeterministicSnapshot{
		Lane:          "p2",
		Host:          "codex",
		Goal:          "phase2 goal",
		Summary:       "phase2 summary",
		Card:          "phase2 card",
		AnomalyScore:  0.75,
		TriggerReason: "pre_compact",
		CapturedAt:    time.Now().UTC().Format(time.RFC3339Nano),
	}, DeterministicSaveOptions{NoCreateRootMarker: true}); err != nil {
		t.Fatalf("save phase2 snapshot after migration: %v", err)
	}
	ds, err := rw.ReadDeterministicSnapshot(context.Background(), root, "p2")
	if err != nil {
		t.Fatalf("read phase2 snapshot: %v", err)
	}
	if ds.TriggerReason != "pre_compact" || ds.AnomalyScore != 0.75 {
		t.Fatalf("unexpected migrated snapshot fields: %+v", ds)
	}
}

func TestOpenRejectsForeignEmptyAndIncompleteDatabases(t *testing.T) {
	t.Run("relative dir rejected", func(t *testing.T) {
		if _, err := Open("relative/ops-dir", true); err == nil {
			t.Fatal("expected relative directory to be rejected")
		}
	})

	t.Run("foreign sqlite database refused without mutation", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "operations.db")
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec("CREATE TABLE foreign_notes(id INTEGER PRIMARY KEY, body TEXT)"); err != nil {
			raw.Close()
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dbPath, 0600); err != nil {
			t.Fatal(err)
		}

		for _, write := range []bool{false, true} {
			s, err := Open(dir, write)
			if err == nil || !strings.Contains(err.Error(), "not an operations database") {
				if s != nil {
					s.Close()
				}
				t.Fatalf("Open(write=%v) expected foreign DB error, got %v", write, err)
			}
		}

		verifyDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer verifyDB.Close()
		var tables int
		if err := verifyDB.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='ops_metadata'").Scan(&tables); err != nil {
			t.Fatal(err)
		}
		if tables != 0 {
			t.Fatal("foreign database was mutated by Open")
		}
	})

	t.Run("empty file readonly fails and writable initializes", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "operations.db")
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dbPath, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir, false); err == nil || !strings.Contains(err.Error(), "not initialized") {
			t.Fatalf("expected uninitialized readonly error, got %v", err)
		}
		rw, err := Open(dir, true)
		if err != nil {
			t.Fatalf("writable open on empty operations.db failed: %v", err)
		}
		defer rw.Close()
		if !strings.HasPrefix(rw.ID, "ops-") {
			t.Fatalf("expected initialized ops store ID, got %q", rw.ID)
		}
	})

	t.Run("schema v2 missing writer column rejected", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "operations.db")
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		broken := strings.Replace(schema, "body TEXT NOT NULL, writer TEXT, created_at", "body TEXT NOT NULL, created_at", 1)
		if _, err := raw.Exec(broken); err != nil {
			raw.Close()
			t.Fatal(err)
		}
		if _, err := raw.Exec("INSERT INTO ops_metadata(key,value) VALUES ('kind','operations'),('schema_version','2'),('store_id','ops-broken')"); err != nil {
			raw.Close()
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dbPath, 0600); err != nil {
			t.Fatal(err)
		}
		for _, write := range []bool{false, true} {
			s, err := Open(dir, write)
			if err == nil || !strings.Contains(err.Error(), "writer schema is incomplete") {
				if s != nil {
					s.Close()
				}
				t.Fatalf("Open(write=%v) expected incomplete writer schema error, got %v", write, err)
			}
		}
	})
}

func TestSQLiteBusyClassificationAndRetry(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "sqlite_busy", err: errors.New("SQLITE_BUSY: database is locked"), want: true},
		{name: "database is locked", err: errors.New("Database Is Locked"), want: true},
		{name: "table locked", err: errors.New("database table is locked"), want: true},
		{name: "other error", err: errors.New("constraint failed"), want: false},
	}
	for _, tc := range cases {
		if got := isSQLiteBusyError(tc.err); got != tc.want {
			t.Errorf("%s: isSQLiteBusyError(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}

	attempts := 0
	err := retrySQLiteBusy(time.Now().Add(200*time.Millisecond), func() error {
		attempts++
		if attempts < 3 {
			return errors.New("SQLITE_BUSY")
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatalf("expected retry to succeed on attempt 3, got attempts=%d err=%v", attempts, err)
	}

	nonBusyAttempts := 0
	nonBusyErr := errors.New("syntax error")
	err = retrySQLiteBusy(time.Now().Add(200*time.Millisecond), func() error {
		nonBusyAttempts++
		return nonBusyErr
	})
	if !errors.Is(err, nonBusyErr) || nonBusyAttempts != 1 {
		t.Fatalf("non-busy error should not retry: attempts=%d err=%v", nonBusyAttempts, err)
	}

	expiredAttempts := 0
	busyErr := errors.New("database is locked")
	err = retrySQLiteBusy(time.Now().Add(-time.Millisecond), func() error {
		expiredAttempts++
		return busyErr
	})
	if !errors.Is(err, busyErr) || expiredAttempts != 1 {
		t.Fatalf("expired deadline should stop after 1 attempt: attempts=%d err=%v", expiredAttempts, err)
	}
}

func TestOpenIsolatedHomeAndDataDirRoundTrip(t *testing.T) {
	isolatedHome := t.TempDir()
	isolatedData := filepath.Join(t.TempDir(), "ops-data")
	root := t.TempDir()

	t.Setenv("HOME", isolatedHome)
	t.Setenv("RECALLDOCK_DATA_DIR", isolatedData)

	resolvedDir, err := DataDir()
	if err != nil {
		t.Fatalf("DataDir: %v", err)
	}
	if resolvedDir != isolatedData {
		t.Fatalf("DataDir = %q, want %q", resolvedDir, isolatedData)
	}

	s, err := Open(resolvedDir, true)
	if err != nil {
		t.Fatalf("Open writable: %v", err)
	}
	cp := Checkpoint{
		Checkpoint: worklog.Checkpoint{
			Goal:    "Slice C isolated verification",
			Summary: "Initial checkpoint in isolated data dir",
			Next:    []string{"append event"},
		},
		Status: "active",
	}
	snap1, err := s.Save(root, "slice-c", 0, cp)
	if err != nil || snap1.Generation != 1 {
		s.Close()
		t.Fatalf("Save gen 1: %+v %v", snap1, err)
	}
	nextSummary := "Updated after isolated event"
	snap2, err := s.Append(root, "slice-c", 1, Event{
		ID:               "ev-isolated-1",
		InputFingerprint: "fp-1",
		Kind:             "validation",
		Status:           "verified",
		Summary:          "isolated event summary",
		Evidence:         "ok",
	}, Patch{Summary: &nextSummary})
	if err != nil || snap2.Generation != 2 {
		s.Close()
		t.Fatalf("Append gen 2: %+v %v", snap2, err)
	}
	doc, err := s.Doctor()
	if err != nil || doc["integrity"] != "ok" || doc["tasks"] != 1 || doc["checkpoints"] != 2 {
		s.Close()
		t.Fatalf("Doctor unexpected: %+v %v", doc, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	ro, err := Open(resolvedDir, false)
	if err != nil {
		t.Fatalf("Open readonly: %v", err)
	}
	defer ro.Close()

	got, err := ro.Read(root, "slice-c", 0)
	if err != nil || got.Generation != 2 || got.Checkpoint.Summary != nextSummary {
		t.Fatalf("Read latest: %+v %v", got, err)
	}
	page, err := ro.Find(root, FindOptions{Query: "isolated"})
	if err != nil || len(page.Tasks) != 1 || page.Tasks[0].Lane != "slice-c" {
		t.Fatalf("Find: %+v %v", page, err)
	}
	hist, err := ro.History(root, "slice-c", 0, 5)
	if err != nil || len(hist.Tasks) != 2 || !hist.Tasks[0].HasEvent || hist.Tasks[1].HasEvent {
		t.Fatalf("History: %+v %v", hist, err)
	}
	evBody, err := ro.Event(root, "slice-c", 2)
	if err != nil || !strings.Contains(string(evBody), "ev-isolated-1") {
		t.Fatalf("Event gen 2: %q %v", string(evBody), err)
	}
	if _, err := ro.Event(root, "slice-c", 1); !errors.Is(err, ErrNoEventAtGeneration) {
		t.Fatalf("Event gen 1 expected ErrNoEventAtGeneration, got %v", err)
	}
}

func TestValidateFindOptionsAndCursorBoundaries(t *testing.T) {
	cases := []struct {
		name    string
		opts    FindOptions
		wantErr bool
	}{
		{name: "default empty", opts: FindOptions{}, wantErr: false},
		{name: "valid recent cursor", opts: FindOptions{Order: "recent", After: "recent:42", Status: "active", Limit: 10}, wantErr: false},
		{name: "valid lane cursor", opts: FindOptions{Order: "lane", After: "lane-1", Status: "all", Limit: 20}, wantErr: false},
		{name: "negative limit", opts: FindOptions{Limit: -1}, wantErr: true},
		{name: "limit too large", opts: FindOptions{Limit: 21}, wantErr: true},
		{name: "invalid status", opts: FindOptions{Status: "paused"}, wantErr: true},
		{name: "invalid order", opts: FindOptions{Order: "oldest"}, wantErr: true},
		{name: "recent cursor missing prefix", opts: FindOptions{Order: "recent", After: "42"}, wantErr: true},
		{name: "recent cursor zero", opts: FindOptions{Order: "recent", After: "recent:0"}, wantErr: true},
		{name: "recent cursor non-numeric", opts: FindOptions{Order: "recent", After: "recent:abc"}, wantErr: true},
		{name: "lane cursor invalid pattern", opts: FindOptions{Order: "lane", After: "Bad/Lane"}, wantErr: true},
	}
	for _, tc := range cases {
		err := ValidateFindOptions(tc.opts)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: ValidateFindOptions(%+v) err=%v, wantErr=%v", tc.name, tc.opts, err, tc.wantErr)
		}
	}

	if got := pageLimit(0); got != 5 {
		t.Errorf("pageLimit(0) = %d, want 5", got)
	}
	if got := pageLimit(21); got != 5 {
		t.Errorf("pageLimit(21) = %d, want 5", got)
	}
	if got := pageLimit(12); got != 12 {
		t.Errorf("pageLimit(12) = %d, want 12", got)
	}
	if got := taskCursor(Task{ID: 7, Lane: "alpha"}, "recent"); got != "recent:7" {
		t.Errorf("taskCursor recent = %q, want recent:7", got)
	}
	if got := taskCursor(Task{ID: 7, Lane: "alpha"}, "lane"); got != "alpha" {
		t.Errorf("taskCursor lane = %q, want alpha", got)
	}
}

func TestCanonicalRootAndReadMarkerBoundaries(t *testing.T) {
	if _, _, err := canonicalRoot("relative/path"); err == nil {
		t.Fatal("expected relative root error")
	}
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if _, _, err := canonicalRoot(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for missing root, got %v", err)
	}
	overlongRoot := filepath.Join(filepath.VolumeName(os.TempDir())+string(os.PathSeparator), strings.Repeat("a", 1025))
	if _, _, err := canonicalRoot(overlongRoot); !errors.Is(err, ErrIdentity) {
		t.Fatalf("expected ErrIdentity for overlong root, got %v", err)
	}

	t.Run("readMarker rejects non-dir .recalldock", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".recalldock"), []byte("file"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readMarker(root); !errors.Is(err, ErrIdentity) {
			t.Fatalf("expected ErrIdentity, got %v", err)
		}
	})

	t.Run("readMarker rejects invalid version json and oversize", func(t *testing.T) {
		for _, payload := range []string{
			`{"version":2,"store_id":"ops-1","workspace_id":"ws-1","root":"/tmp","identity":"id"}`,
			`not-json`,
			strings.Repeat(" ", 4097),
		} {
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, ".recalldock"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, ".recalldock", "ops-root.json"), []byte(payload), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := readMarker(root); !errors.Is(err, ErrIdentity) {
				t.Fatalf("payload len=%d expected ErrIdentity, got %v", len(payload), err)
			}
		}
	})
}
