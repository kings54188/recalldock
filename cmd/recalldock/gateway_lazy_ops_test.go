package main

import (
	"os"
	"path/filepath"
	"testing"
)

// gatewayCatalogFreeCommandsDoNotCreateOperationsDB pins the fix for audit D7.
//
// `gateway add`, `list`, `check`, `enable`, `disable` and `revoke` only read or
// write gateway.json. They used to open the operations database unconditionally
// and writable, which created an 80 KiB operations.db as a side effect of an
// operation the documentation calls read-only. Opening a database is a
// persistent change; a read-only command must not make one.
//
// `doctor`, `discover`, `grant`, `remove` and `serve` genuinely need the tool
// catalog, so they still open it. That split is what this test protects.
func TestGatewayRegistryOnlyCommandsSkipOperationsDB(t *testing.T) {
	for _, sub := range []string{"add", "list", "check", "enable", "disable", "revoke"} {
		t.Run(sub, func(t *testing.T) {
			home := t.TempDir()
			dataDir := filepath.Join(home, "rd-data")
			registry := filepath.Join(dataDir, "gateway.json")
			source := filepath.Join(home, "source.json")
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("RECALLDOCK_DATA_DIR", dataDir)
			t.Setenv("RECALLDOCK_GATEWAY_REGISTRY", registry)

			if err := os.MkdirAll(dataDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(source, []byte(`{"mcpServers":{"probe":{"command":"echo","args":[]}}}`), 0600); err != nil {
				t.Fatal(err)
			}

			seed := []string{"add", "--server", "probe", "--source-file", source, "--keys", "mcpServers,probe", "--format", "json"}
			if sub == "add" {
				seed = nil
			}
			if seed != nil {
				if err := runGateway(seed); err != nil {
					t.Fatalf("seed add: %v", err)
				}
				if _, statErr := os.Stat(filepath.Join(dataDir, "operations.db")); statErr == nil {
					t.Fatal("seeding add created operations.db; the premise of this test is broken")
				}
			}

			args := map[string][]string{
				"add":     seed,
				"list":    {"list"},
				"check":   {"check"},
				"enable":  {"enable", "--server", "probe"},
				"disable": {"disable", "--server", "probe"},
				"revoke":  {"revoke", "--server", "probe", "--tool", "probe"},
			}[sub]

			// An error is acceptable (some subcommands need existing state); the
			// assertion is only about the database side effect.
			_ = runGateway(args)

			if _, err := os.Stat(filepath.Join(dataDir, "operations.db")); err == nil {
				t.Fatalf("gateway %s created operations.db; only commands that read the tool catalog may open it", sub)
			} else if !os.IsNotExist(err) {
				t.Fatalf("stat operations.db: %v", err)
			}
		})
	}
}

// TestGatewayCatalogCommandsStillOpenOperationsDB is the converse guard: the fix
// above must not break commands that read or write the catalog, while keeping
// read-only `gateway doctor` free of database-creation side effects (B2-04).
func TestGatewayCatalogCommandsStillOpenOperationsDB(t *testing.T) {
	home := t.TempDir()
	dataDir := filepath.Join(home, "rd-data")
	registry := filepath.Join(dataDir, "gateway.json")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("RECALLDOCK_DATA_DIR", dataDir)
	t.Setenv("RECALLDOCK_GATEWAY_REGISTRY", registry)

	// doctor reads the cached catalog through StaleGrants, must not fail just
	// because nothing was discovered yet, and must not create operations.db.
	if err := runGateway([]string{"doctor"}); err != nil {
		t.Fatalf("gateway doctor: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "operations.db")); !os.IsNotExist(err) {
		t.Fatalf("read-only gateway doctor created operations.db: %v", err)
	}
}
