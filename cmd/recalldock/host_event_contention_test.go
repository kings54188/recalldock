package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/store"
)

func TestNativeLifecycleProcessFailsOpenUnderSQLiteLock(t *testing.T) {
	if host := os.Getenv("RD_LIFECYCLE_TEST_HOST"); host != "" {
		os.Args = []string{"recalldock", "host-event", host}
		if host == "antigravity" {
			os.Args = append(os.Args, "--event", "SessionStart")
		}
		main()
		os.Exit(0)
	}
	cfg, root := testConfig(t), t.TempDir()
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.CreateRegisteredProject("Lifecycle contention")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindProjectRoot(project.ID, root); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	ops, err := opsstore.Open(cfg.DataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.Close(); err != nil {
		t.Fatal(err)
	}
	for _, dbName := range []string{"recalldock.db", "operations.db"} {
		t.Run(dbName, func(t *testing.T) {
			db, err := sql.Open("sqlite", filepath.Join(cfg.DataDir, dbName))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			conn, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
				t.Fatal(err)
			}
			defer conn.ExecContext(context.Background(), "ROLLBACK")
			for _, host := range []string{"codex", "claude-code", "antigravity"} {
				t.Run(host, func(t *testing.T) {
					event := map[string]any{"session_id": "contended-" + strings.Split(dbName, ".")[0], "cwd": root, "hook_event_name": "SessionStart"}
					if host == "antigravity" {
						event = map[string]any{"conversationId": event["session_id"], "workspacePaths": []string{root}}
					}
					body, _ := json.Marshal(event)
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNativeLifecycleProcessFailsOpenUnderSQLiteLock$")
					cmd.Env = append(os.Environ(), "RD_LIFECYCLE_TEST_HOST="+host, "RECALLDOCK_DATA_DIR="+cfg.DataDir, "GORACE=atexit_sleep_ms=0")
					cmd.Stdin = bytes.NewReader(body)
					var stderr bytes.Buffer
					cmd.Stderr = &stderr
					start := time.Now()
					out, err := cmd.Output()
					elapsed := time.Since(start)
					t.Logf("exit 0 target <=500 ms, elapsed %s", elapsed)
					if err != nil || elapsed > 500*time.Millisecond || len(out) != 0 || stderr.String() != "RecallDock lifecycle: session registration skipped\n" {
						t.Fatalf("lifecycle process did not fail open: %v %s %q %q", err, elapsed, out, stderr.String())
					}
				})
			}
		})
	}
}
