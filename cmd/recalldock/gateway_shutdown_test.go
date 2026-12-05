package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"recalldock.local/recalldock/internal/opsstore"
)

func TestNormalizeGatewayServeError(t *testing.T) {
	if err := normalizeGatewayServeError(context.Background(), nil); err != nil {
		t.Fatalf("nil error -> %v", err)
	}
	if err := normalizeGatewayServeError(context.Background(), io.EOF); err != nil {
		t.Fatalf("io.EOF -> %v, want nil", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := normalizeGatewayServeError(canceledCtx, context.Canceled); err != nil {
		t.Fatalf("canceled ctx + context.Canceled -> %v, want nil", err)
	}
	boom := errors.New("unexpected io failure")
	if err := normalizeGatewayServeError(context.Background(), boom); !errors.Is(err, boom) {
		t.Fatalf("unexpected error should be preserved, got %v", err)
	}
	if err := normalizeGatewayServeError(context.Background(), context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("context.Canceled with active ctx should not be swallowed, got %v", err)
	}
}

func TestEndHostSessionByIDAndGatewayShutdownExitZero(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess test in -short mode")
	}

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to resolve test source file path")
	}
	pkgDir := filepath.Dir(thisFile)
	binPath := filepath.Join(t.TempDir(), "recalldock-shutdown-test")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	buildCmd.Dir = pkgDir
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build temp binary: %v\n%s", err, string(out))
	}

	queryEndedAt := func(dataDir, id string) sql.NullString {
		db, err := sql.Open("sqlite", filepath.Join(dataDir, "operations.db"))
		if err != nil {
			t.Fatalf("open operations.db: %v", err)
		}
		defer db.Close()
		var ended sql.NullString
		if err := db.QueryRow("SELECT ended_at FROM host_sessions WHERE id=?", id).Scan(&ended); err != nil {
			t.Fatalf("query host_sessions(%s): %v", id, err)
		}
		return ended
	}

	// Case 1: Close stdin (EOF) -> exit 0 and ended_at populated.
	t.Run("stdin_eof", func(t *testing.T) {
		dataDir := t.TempDir()
		workDir := t.TempDir()
		regPath := filepath.Join(dataDir, "gateway.json")
		if err := os.WriteFile(regPath, []byte(`{"version":1,"servers":{}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ops, err := opsstore.Open(dataDir, true)
		if err != nil {
			t.Fatal(err)
		}
		sid := "antigravity-shutdown-eof-001"
		if err := ops.RegisterHostSession(sid, "antigravity", workDir); err != nil {
			ops.Close()
			t.Fatal(err)
		}
		ops.Close()

		cmd := exec.Command(binPath, "gateway", "serve", "--registry", regPath, "--host", "antigravity", "--host-session", sid)
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(), "RECALLDOCK_DATA_DIR="+dataDir)
		stdinPipe, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(150 * time.Millisecond)
		_ = stdinPipe.Close()

		if err := cmd.Wait(); err != nil {
			t.Fatalf("expected exit 0 on stdin EOF, got %v", err)
		}
		ended := queryEndedAt(dataDir, sid)
		if !ended.Valid || ended.String == "" {
			t.Fatalf("expected ended_at to be populated on stdin EOF, got %+v", ended)
		}
	})

	// Case 2: SIGTERM -> exit 0 and ended_at populated (Unix).
	if runtime.GOOS != "windows" {
		t.Run("sigterm", func(t *testing.T) {
			dataDir := t.TempDir()
			workDir := t.TempDir()
			regPath := filepath.Join(dataDir, "gateway.json")
			if err := os.WriteFile(regPath, []byte(`{"version":1,"servers":{}}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			ops, err := opsstore.Open(dataDir, true)
			if err != nil {
				t.Fatal(err)
			}
			sid := "antigravity-shutdown-term-002"
			if err := ops.RegisterHostSession(sid, "antigravity", workDir); err != nil {
				ops.Close()
				t.Fatal(err)
			}
			ops.Close()

			cmd := exec.Command(binPath, "gateway", "serve", "--registry", regPath, "--host", "antigravity", "--host-session", sid)
			cmd.Dir = workDir
			cmd.Env = append(os.Environ(), "RECALLDOCK_DATA_DIR="+dataDir)
			stdinPipe, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdinPipe.Close()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(200 * time.Millisecond)
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatalf("send SIGTERM: %v", err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("expected exit 0 on SIGTERM, got %v", err)
			}
			ended := queryEndedAt(dataDir, sid)
			if !ended.Valid || ended.String == "" {
				t.Fatalf("expected ended_at to be populated on SIGTERM, got %+v", ended)
			}
		})
	}
}
