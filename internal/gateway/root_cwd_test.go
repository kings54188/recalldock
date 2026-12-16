package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func TestCWDProbeBackend(t *testing.T) {
	trace := os.Getenv("RECALLDOCK_GATEWAY_TEST_CWD_TRACE")
	if trace == "" {
		return
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(trace, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(canonicalPath(cwd) + "\n")
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("record process start: %v %v", err, closeErr)
	}
	tool := mcp.NewTool("cwd")
	if _, err := os.Stat("issue9-schema-v2"); err == nil {
		tool = mcp.NewTool("cwd", mcp.WithString("new_field"))
	}
	api := server.NewMCPServer("cwd-probe", "1", server.WithToolCapabilities(false))
	api.AddTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if err := os.WriteFile(trace+".called", []byte("dispatched"), 0600); err != nil {
			return nil, err
		}
		return mcp.NewToolResultText(canonicalPath(cwd)), nil
	})
	_ = server.NewStdioServer(api).Listen(context.Background(), os.Stdin, os.Stdout)
	os.Exit(0)
}

func writeGatewayRuntime(t *testing.T, source Source, rt Runtime) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"mcpServers": map[string]Runtime{"test": rt}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source.Path, body, 0600); err != nil {
		t.Fatal(err)
	}
}

func setCWDFromRoots(t *testing.T, p *Pool, roots ...string) {
	t.Helper()
	if err := p.Update(func(reg *Registry) error {
		s := reg.Servers["test"]
		s.CWDFromRoots = roots
		reg.Servers["test"] = s
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func configureCWDProbe(t *testing.T, p *Pool, trace, explicitCWD string, roots ...string) (Source, Runtime) {
	t.Helper()
	reg, err := p.registry()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	rt := Runtime{
		Type: "stdio", Command: exe, Args: []string{"-test.run=^TestCWDProbeBackend$"}, CWD: explicitCWD,
		Env: map[string]string{"RECALLDOCK_GATEWAY_TEST_CWD_TRACE": trace},
	}
	source := reg.Servers["test"].Source
	writeGatewayRuntime(t, source, rt)
	setCWDFromRoots(t, p, roots...)
	p.Trust = "agent"
	return source, rt
}

func discoverCWDProbe(t *testing.T, p *Pool) {
	t.Helper()
	if _, _, err := p.Discover("test"); err != nil {
		t.Fatalf("discover cwd probe: %v", err)
	}
}

func assertCWDStarts(t *testing.T, trace string, want ...string) {
	t.Helper()
	body, err := os.ReadFile(trace)
	var paths []string
	for _, path := range want {
		paths = append(paths, canonicalPath(path)+"\n")
	}
	if err != nil || string(body) != strings.Join(paths, "") {
		t.Fatalf("process cwd trace = %q (%v), want %q", body, err, paths)
	}
}

func callCWDProbe(t *testing.T, p *Pool, req CallRequest, want string) string {
	t.Helper()
	r, token, err := p.Call(t.Context(), req)
	assertCWDResult(t, r, err, want)
	return token
}

func assertCWDResult(t *testing.T, r *mcp.CallToolResult, err error, want string) {
	t.Helper()
	if err != nil || r == nil || r.IsError {
		t.Fatalf("probe call: %+v %v", r, err)
	}
	if got := schemaText(t, r); got != canonicalPath(want) {
		t.Fatalf("backend cwd = %q, want %q", got, want)
	}
}

func TestGatewayRootCWDPrecedence(t *testing.T) {
	fallback, explicit, root := backendWorkDir(t), backendWorkDir(t), backendWorkDir(t)
	t.Chdir(fallback)
	for _, tc := range []struct {
		name, explicit, want string
		roots                []string
	}{
		{"explicit", explicit, explicit, []string{canonicalPath(explicit)}},
		{"legacy", "", fallback, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, trace := poolFixture(t, false)
			configureCWDProbe(t, p, trace, tc.explicit, tc.roots...)
			discoverCWDProbe(t, p)
			callCWDProbe(t, p, CallRequest{Server: "test", Tool: "cwd", Root: root, Session: "s"}, tc.want)
			assertCWDStarts(t, trace, tc.want, tc.want)
		})
	}
}

func TestGatewayRootCWDLeaseIsolation(t *testing.T) {
	fallback, a, b := backendWorkDir(t), backendWorkDir(t), backendWorkDir(t)
	t.Chdir(fallback)
	t.Run("stateful", func(t *testing.T) {
		p, _, trace := poolFixture(t, true)
		configureCWDProbe(t, p, trace, "", canonicalPath(a), canonicalPath(b))
		discoverCWDProbe(t, p)
		req := CallRequest{Server: "test", Tool: "cwd", Root: a, Session: "first"}
		const calls = 8
		type response struct {
			result *mcp.CallToolResult
			token  string
			err    error
		}
		start, done := make(chan struct{}), make(chan response, calls)
		for i := range calls {
			call := req
			if i%2 == 0 {
				call.Root += string(os.PathSeparator) + "."
			}
			go func() {
				<-start
				result, token, err := p.Call(t.Context(), call)
				done <- response{result, token, err}
			}()
		}
		close(start)
		var first string
		for range calls {
			r := <-done
			assertCWDResult(t, r.result, r.err, a)
			if first == "" {
				first = r.token
			}
			if r.token == "" || r.token != first {
				t.Fatalf("same canonical root/session returned different leases: %q and %q", first, r.token)
			}
		}
		assertCWDStarts(t, trace, fallback, a)

		otherRoot, otherSession := req, req
		otherRoot.Root, otherSession.Session = b, "second"
		for _, other := range []CallRequest{otherRoot, otherSession} {
			other.Lease = first
			if _, _, err := p.Call(t.Context(), other); !errors.Is(err, ErrLease) {
				t.Fatalf("cross root/session lease accepted: %v", err)
			}
		}
		second := callCWDProbe(t, p, otherRoot, b)
		third := callCWDProbe(t, p, otherSession, a)
		if second == "" || third == "" || second == first || third == first || second == third {
			t.Fatalf("expected three independent leases: %q, %q, %q", first, second, third)
		}
		assertCWDStarts(t, trace, fallback, a, b, a)
	})
	t.Run("stateless", func(t *testing.T) {
		p, _, trace := poolFixture(t, false)
		configureCWDProbe(t, p, trace, "", canonicalPath(a), canonicalPath(b))
		discoverCWDProbe(t, p)
		for _, root := range []string{a, b, a} {
			if token := callCWDProbe(t, p, CallRequest{Server: "test", Tool: "cwd", Root: root, Session: "s"}, root); token != "" {
				t.Fatalf("stateless call returned a lease: %q", token)
			}
		}
		assertCWDStarts(t, trace, fallback, a, b, a)
	})
}

func createCWDDirectoryAlias(t *testing.T, path, target string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", path, target).CombinedOutput(); err != nil {
			t.Fatalf("create directory junction: %v %s", err, out)
		}
	} else if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayRootCWDRejectsUnauthorizedStarts(t *testing.T) {
	unbound, allowed, other := backendWorkDir(t), backendWorkDir(t), backendWorkDir(t)
	t.Chdir(unbound)
	p, _, trace := poolFixture(t, true)
	parent := t.TempDir()
	removed := filepath.Join(parent, "stale-approval")
	if err := os.Mkdir(removed, 0700); err != nil {
		t.Fatal(err)
	}
	configureCWDProbe(t, p, trace, "", canonicalPath(allowed), canonicalPath(removed))
	discoverCWDProbe(t, p)
	if err := os.Rename(removed, filepath.Join(parent, "original-approval")); err != nil {
		t.Fatal(err)
	}
	createCWDDirectoryAlias(t, removed, other)
	file := filepath.Join(allowed, "file")
	if err := os.WriteFile(file, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(allowed, "escape")
	createCWDDirectoryAlias(t, escape, other)
	child := filepath.Join(allowed, "unlisted-child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	req := CallRequest{Server: "test", Tool: "cwd", Session: "s"}
	for _, tc := range []struct {
		name, root, want string
	}{
		{"relative", "relative", "approval_required"},
		{"missing", filepath.Join(allowed, "missing"), "existing local directory"},
		{"file", file, "existing local directory"},
		{"unapproved", other, "approval_required"},
		{"unapproved-descendant", child, "approval_required"},
		{"escape", escape, "approval_required"},
		{"replaced-approval", removed, "approval_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req.Root = tc.root
			if _, _, err := p.Call(t.Context(), req); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("unexpected path check: %v", err)
			}
		})
	}

	p.Trust = "strict"
	req.Root = allowed
	if _, _, err := p.Call(t.Context(), req); !errors.Is(err, ErrApproval) {
		t.Fatalf("cwd approval substituted for a strict grant: %v", err)
	}
	if _, err := p.Grant("test", GrantOptions{Tool: "cwd", Roots: []string{other}, ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Call(t.Context(), req); !errors.Is(err, ErrApproval) {
		t.Fatalf("strict grant for a different root matched: %v", err)
	}
	req.Root = other
	if _, _, err := p.Call(t.Context(), req); !errors.Is(err, ErrApproval) {
		t.Fatalf("read-only grant authorized an unlisted cwd: %v", err)
	}
	if _, err := p.Grant("test", GrantOptions{Tool: "cwd", Roots: []string{"*"}, ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Call(t.Context(), req); !errors.Is(err, ErrApproval) {
		t.Fatalf("wildcard grant authorized an unlisted cwd: %v", err)
	}
	assertCWDStarts(t, trace, unbound)

	alias := filepath.Join(parent, "approved-alias")
	createCWDDirectoryAlias(t, alias, allowed)
	grant, err := p.Grant("test", GrantOptions{Tool: "cwd", Roots: []string{alias}, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(grant.Roots) != 1 || grant.Roots[0] != canonicalPath(allowed) {
		t.Fatalf("grant for call-root cwd did not store the resolved directory: %+v", grant.Roots)
	}
	req.Root = alias
	token := callCWDProbe(t, p, req, allowed)
	if got := p.ownedLease("test", alias, req.Session); token == "" || got != token {
		t.Fatalf("lookup using the approved alias returned %q, want lease %q", got, token)
	}
	assertCWDStarts(t, trace, unbound, allowed)
}

func TestGatewayRootCWDWindowsPaths(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows drive and UNC path semantics")
	}
	unbound, parent := backendWorkDir(t), backendWorkDir(t)
	t.Chdir(unbound)
	approved := filepath.Join(parent, "有 空格的目录")
	if err := os.Mkdir(approved, 0700); err != nil {
		t.Fatal(err)
	}
	approved = canonicalPath(approved)
	volume := filepath.VolumeName(approved)
	if len(volume) != 2 || volume[1] != ':' {
		t.Skip("test requires a local drive for temporary files")
	}
	p, _, trace := poolFixture(t, false)
	configureCWDProbe(t, p, trace, "", approved)
	discoverCWDProbe(t, p)
	req := CallRequest{Server: "test", Tool: "cwd", Session: "s"}
	for _, path := range []string{volume + "relative", `\\localhost\issue9-unapproved`} {
		req.Root = path
		if _, _, err := p.Call(t.Context(), req); err == nil {
			t.Fatalf("accepted non-local absolute directory: %q", path)
		}
	}
	assertCWDStarts(t, trace, unbound)
	req.Root = strings.ToLower(volume) + approved[len(volume):]
	callCWDProbe(t, p, req, approved)
	assertCWDStarts(t, trace, unbound, approved)
}

func TestGatewayRootCWDDoesNotSearchCallDirectory(t *testing.T) {
	unbound, trustedBin, approved := backendWorkDir(t), t.TempDir(), backendWorkDir(t)
	t.Chdir(unbound)
	p, _, trace := poolFixture(t, false)
	source, rt := configureCWDProbe(t, p, trace, "", canonicalPath(approved))
	body, err := os.ReadFile(rt.Command)
	if err != nil {
		t.Fatal(err)
	}
	name := "rd-issue9-cwd-probe"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	trustedCommand := filepath.Join(trustedBin, name)
	if err := os.WriteFile(trustedCommand, body, 0700); err != nil {
		t.Fatal(err)
	}
	rt.Command = name
	rt.Env["PATH"] = "." + string(os.PathListSeparator) + trustedBin
	writeGatewayRuntime(t, source, rt)
	discoverCWDProbe(t, p)
	if err := os.Rename(trustedCommand, filepath.Join(approved, name)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Call(t.Context(), CallRequest{Server: "test", Tool: "cwd", Root: approved, Session: "s"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("looked up command in requested cwd: %v", err)
	}
	assertCWDStarts(t, trace, unbound)
}

func TestGatewayRootCWDConfigChangeRetiresLeases(t *testing.T) {
	unbound, a, b := backendWorkDir(t), backendWorkDir(t), backendWorkDir(t)
	t.Chdir(unbound)
	p, _, trace := poolFixture(t, true)
	configureCWDProbe(t, p, trace, "", canonicalPath(a))
	discoverCWDProbe(t, p)
	req := CallRequest{Server: "test", Tool: "cwd", Root: a, Session: "s"}
	first := callCWDProbe(t, p, req, a)

	setCWDFromRoots(t, p, canonicalPath(a), canonicalPath(b))
	req.Lease = first
	if _, _, err := p.Call(t.Context(), req); !errors.Is(err, ErrChanged) {
		t.Fatalf("changed cwd config did not require discovery: %v", err)
	}
	if err := p.Release(first); !errors.Is(err, ErrLease) {
		t.Fatalf("stale lease survived configuration change: %v", err)
	}
	assertCWDStarts(t, trace, unbound, a)

	// Exercise the path used when an operator runs the CLI discover command
	// while a different gateway process is serving calls.
	external := NewPool(p.RegistryPath, p.Ops)
	defer external.Close()
	discoverCWDProbe(t, external)
	req.Lease, req.Root = "", b
	second := callCWDProbe(t, p, req, b)
	if first == "" || second == "" || second == first {
		t.Fatalf("unexpected leases across rediscovery: %q, %q", first, second)
	}
	setCWDFromRoots(t, p, canonicalPath(b))
	discoverCWDProbe(t, p)
	if err := p.Release(second); !errors.Is(err, ErrLease) {
		t.Fatalf("refresh kept an old idle lease: %v", err)
	}
	req.Lease = second
	if _, _, err := p.Call(t.Context(), req); !errors.Is(err, ErrLease) {
		t.Fatalf("refresh accepted old lease: %v", err)
	}
	assertCWDStarts(t, trace, unbound, a, unbound, b, unbound)
}

func TestGatewayRootCWDRefreshAndLiveSchema(t *testing.T) {
	unbound, approved := backendWorkDir(t), backendWorkDir(t)
	t.Chdir(unbound)
	p, _, trace := poolFixture(t, true)
	configureCWDProbe(t, p, trace, "", canonicalPath(approved))
	if err := os.WriteFile(filepath.Join(approved, "issue9-schema-v2"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	c, err := client.NewInProcessClient(NewServer(p))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION}}); err != nil {
		t.Fatal(err)
	}
	desc := schemaCall(t, ctx, c, "tools_describe", map[string]any{"server": "test", "tool": "cwd", "refresh": true})
	if desc.IsError {
		t.Fatal(schemaText(t, desc))
	}
	r := schemaCall(t, ctx, c, "tools_call", map[string]any{"server": "test", "tool": "cwd", "root": approved, "arguments": map[string]any{}})
	if !r.IsError || !strings.Contains(schemaText(t, r), ErrChanged.Error()) {
		t.Fatalf("root-dependent live schema did not fail closed: %+v", r)
	}
	assertCWDStarts(t, trace, unbound, approved)
	if _, err := os.Stat(trace + ".called"); !os.IsNotExist(err) {
		t.Fatalf("business tool was dispatched despite Schema drift: %v", err)
	}
}

func TestGatewayRootCWDDoesNotReachHTTPOrSSE(t *testing.T) {
	for _, kind := range []string{"http", "sse"} {
		t.Run(kind, func(t *testing.T) {
			const probe = "issue9-local-request-root"
			api := server.NewMCPServer("remote-probe", "1")
			api.AddTool(mcp.NewTool("echo"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				args := req.GetArguments()
				if len(args) != 1 || req.GetString("message", "") != "forwarded" {
					t.Errorf("unexpected remote tool arguments: %v", args)
				}
				return mcp.NewToolResultText("received"), nil
			})
			var handler http.Handler
			var suffix string
			if kind == "http" {
				handler = server.NewStreamableHTTPServer(api)
			} else {
				handler, suffix = server.NewSSEServer(api), "/sse"
			}
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				if strings.Contains(r.URL.String(), probe) || bytes.Contains(body, []byte(probe)) {
					t.Error("gateway sent a local root to the remote MCP endpoint")
				}
				for name, values := range r.Header {
					if strings.Contains(strings.ToLower(name), "root") || strings.Contains(strings.Join(values, " "), probe) {
						t.Errorf("gateway sent a root header: %s", name)
					}
				}
				if got := r.Header.Get("X-Operator-Setting"); got != "configured" {
					t.Errorf("operator header = %q", got)
				}
				handler.ServeHTTP(w, r)
			}))
			defer remote.Close()

			p, listed, _ := poolFixture(t, false)
			p.Trust = "agent"
			reg, err := p.registry()
			if err != nil {
				t.Fatal(err)
			}
			writeGatewayRuntime(t, reg.Servers["test"].Source, Runtime{
				Type: kind, URL: remote.URL + suffix, Headers: map[string]string{"X-Operator-Setting": "configured"},
			})
			setCWDFromRoots(t, p, listed)
			if _, _, err := p.Discover("test"); err != nil {
				t.Fatal(err)
			}
			setCWDFromRoots(t, p, t.TempDir())
			result, _, err := p.Call(t.Context(), CallRequest{
				Server: "test", Tool: "echo", Root: filepath.Join(listed, probe), Session: "s",
				Arguments: map[string]any{"message": "forwarded"},
			})
			if err != nil || result.IsError || schemaText(t, result) != "received" {
				t.Fatalf("remote call: %+v %v", result, err)
			}
		})
	}
}
