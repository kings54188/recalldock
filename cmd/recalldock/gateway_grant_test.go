package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"recalldock.local/recalldock/internal/gateway"
	"recalldock.local/recalldock/internal/opsstore"
)

func TestGatewayGrantRecursiveRequiresReadOnly(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	t.Setenv("RECALLDOCK_DATA_DIR", dataDir)
	err := runGateway([]string{
		"grant", "--server", "test", "--tool", "echo", "--root", root, "--recursive",
		"--registry", filepath.Join(root, "gateway.json"),
	})
	if err == nil || err.Error() != "--recursive requires --read-only" {
		t.Fatalf("expected CLI rejection, got %v", err)
	}
	if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected grant touched the data directory: %v", err)
	}
}

func TestGatewayGrantRecursiveCLI(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	dataDir := filepath.Join(dir, "data")
	t.Setenv("RECALLDOCK_DATA_DIR", dataDir)
	registry := filepath.Join(dir, "gateway.json")
	source := gateway.Source{Path: filepath.Join(dir, "source.json"), Format: "json", Keys: []string{"test"}}
	if err := os.WriteFile(source.Path, []byte(`{"test":{"type":"stdio","command":"echo"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runGateway([]string{"add", "--registry", registry, "--server", "test", "--source-file", source.Path, "--keys", "test"}); err != nil {
		t.Fatal(err)
	}
	_, configHash, err := source.Read()
	if err != nil {
		t.Fatal(err)
	}
	ops, err := opsstore.Open(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ops.Close() })
	tool := opsstore.ToolRecord{Server: "test", Name: "echo", ConfigHash: configHash, SchemaHash: strings.Repeat("a", 64), Summary: "Echo"}
	if err := ops.SaveCatalog(tool.Server, configHash, []opsstore.ToolRecord{tool}); err != nil {
		t.Fatal(err)
	}
	for _, recursive := range []bool{false, true} {
		args := []string{"grant", "--registry", registry, "--server", "test", "--tool", "echo", "--root", root, "--read-only"}
		if recursive {
			args = append(args, "--recursive")
		}
		out, _ := captureOutput(t, func() {
			if err := runGateway(args); err != nil {
				t.Fatal(err)
			}
		})
		var grant gateway.Grant
		if err := json.Unmarshal([]byte(out), &grant); err != nil {
			t.Fatal(err)
		}
		if !grant.ReadOnly || grant.Recursive != recursive {
			t.Fatalf("unexpected grant flags: %+v", grant)
		}
	}
	reg, err := gateway.ReadRegistry(registry)
	if err != nil {
		t.Fatal(err)
	}
	grants := reg.Servers["test"].Grants
	if len(grants) != 2 || grants[0].Recursive || !grants[1].Recursive {
		t.Fatalf("unexpected stored grants: %+v", grants)
	}
}

func TestGatewayGrantRecursiveHelp(t *testing.T) {
	withArgs(t, "recalldock", "gateway", "grant", "--help")
	stdout, stderr := captureOutput(t, main)
	if stderr != "" {
		t.Fatalf("unexpected help stderr: %q", stderr)
	}
	for _, phrase := range []string{"--read-only [--recursive]", "operator's declaration and acceptance of risk", "can still cause side effects", "readOnlyHint is advisory", "independent evidence"} {
		if !strings.Contains(stdout, phrase) {
			t.Errorf("help missing %q:\n%s", phrase, stdout)
		}
	}
}
