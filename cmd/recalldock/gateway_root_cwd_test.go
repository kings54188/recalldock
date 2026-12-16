package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"recalldock.local/recalldock/internal/gateway"
	"recalldock.local/recalldock/internal/store"
)

func TestGatewayServeMemoryProjectFromCallRoot(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess test in -short mode")
	}
	bin := filepath.Join(t.TempDir(), "recalldock")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, "./cmd/recalldock")
	build.Dir = repoRootFromCaller(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build RecallDock for stdio test: %v\n%s", err, out)
	}

	home, data, unbound := t.TempDir(), t.TempDir(), t.TempDir()
	env := []string{"HOME=" + home, "USERPROFILE=" + home, "LOCALAPPDATA=" + home, "XDG_CONFIG_HOME=" + home, "RECALLDOCK_DATA_DIR=" + data}
	s, err := store.New(store.Config{DataDir: data})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	type workspace struct {
		project store.RegisteredProject
		binding store.ProjectBinding
		title   string
		noteID  int64
	}
	var workspaces []workspace
	for _, name := range []string{"Project A", "Project B"} {
		root := filepath.Join(t.TempDir(), "项目 "+name)
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		project, err := s.CreateRegisteredProject(name)
		if err != nil {
			t.Fatal(err)
		}
		binding, err := s.BindProjectRoot(project.ID, root)
		if err != nil {
			t.Fatal(err)
		}
		session, title := "seed-"+project.ID, "Gateway cwd record for "+name
		if err := s.CreateSession(session, project.ID, root); err != nil {
			t.Fatal(err)
		}
		noteID, err := s.AddObservation(store.AddObservationParams{
			SessionID: session, Project: project.ID, Type: "decision", Title: title, Content: "gatewayworkspaceprobe", Scope: "project",
		})
		if err != nil {
			t.Fatal(err)
		}
		workspaces = append(workspaces, workspace{project, binding, title, noteID})
	}

	registry, source := filepath.Join(data, "gateway.json"), filepath.Join(data, "memory.json")
	writeJSON := func(path string, value any) {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeJSON(source, map[string]gateway.Runtime{"memory": {
		Type: "stdio", Command: bin, Args: []string{"mcp", "--tools", "mem_current_project,mem_get_observation"},
		Env: map[string]string{"HOME": home, "USERPROFILE": home, "LOCALAPPDATA": home, "XDG_CONFIG_HOME": home, "RECALLDOCK_DATA_DIR": data},
	}})
	definition := gateway.Server{Source: gateway.Source{Path: source, Format: "json", Keys: []string{"memory"}}, Enabled: true, StartAllowed: true}
	for _, w := range workspaces {
		definition.CWDFromRoots = append(definition.CWDFromRoots, w.binding.RootPath)
	}
	stateful := definition
	stateful.Stateful = true
	writeJSON(registry, gateway.Registry{Version: 1, Servers: map[string]gateway.Server{"stateful": stateful, "stateless": definition}})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "gateway", "serve", "--registry", registry)
	cmd.Dir = unbound
	cmd.Env = append(cmd.Environ(), env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	defer stdoutWriter.Close()
	cmd.Stdout = stdoutWriter
	// Keep capturing shutdown diagnostics until the gateway exits.
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = stdoutWriter.Close()
	c := client.NewClient(transport.NewIO(stdout, stdin, nil))
	defer func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Errorf("gateway exit: %v\n%s", err, stderr.String())
		}
	}()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{
		ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION, ClientInfo: mcp.Implementation{Name: "gateway-memory-test", Version: "1"},
	}}); err != nil {
		t.Fatal(err)
	}

	for _, serverID := range []string{"stateful", "stateless"} {
		t.Run(serverID, func(t *testing.T) {
			rpc := func(t *testing.T, tool string, args map[string]any) *mcp.CallToolResult {
				t.Helper()
				r, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: tool, Arguments: args}})
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			desc := rpc(t, "tools_describe", map[string]any{"server": serverID, "refresh": true})
			if desc.IsError {
				t.Fatalf("discover: %+v", desc.Content)
			}
			for i, w := range workspaces {
				t.Run(w.project.Name, func(t *testing.T) {
					call := func(tool string, args map[string]any, wantError bool) string {
						t.Helper()
						r := rpc(t, "tools_call", map[string]any{"server": serverID, "tool": tool, "root": w.binding.RootPath, "arguments": args})
						if len(r.Content) != 1 {
							t.Fatalf("%s: unexpected content: %+v", tool, r.Content)
						}
						value, ok := mcp.AsTextContent(r.Content[0])
						if !ok || r.IsError != wantError {
							t.Fatalf("%s: %s", tool, value.Text)
						}
						return value.Text
					}
					body := call("mem_current_project", map[string]any{}, false)
					var got struct {
						ID     string `json:"project_id"`
						Name   string `json:"project_name"`
						Source string `json:"project_source"`
					}
					if err := json.Unmarshal([]byte(body), &got); err != nil {
						t.Fatalf("decode project identity: %v, %s", err, body)
					}
					if got.ID != w.project.ID || got.Name != w.project.Name || got.Source != "registered_binding" {
						t.Fatalf("wrong project identity for %s: %+v", w.project.Name, got)
					}
					if note := call("mem_get_observation", map[string]any{"id": w.noteID}, false); !strings.Contains(note, w.title) {
						t.Fatalf("observation for %s: %s", w.project.Name, note)
					}
					other := workspaces[1-i]
					if denied := call("mem_get_observation", map[string]any{"id": other.noteID}, true); !strings.Contains(denied, "project_scope_mismatch") {
						t.Fatalf("cross-project read from %s: %s", w.project.Name, denied)
					}
				})
			}
		})
	}
}
