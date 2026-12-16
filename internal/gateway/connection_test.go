package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"recalldock.local/recalldock/internal/retry"
	"recalldock.local/recalldock/internal/store"
)

func TestGatewayStartupRetryRequiresDialRefusal(t *testing.T) {
	ctx := context.Background()
	refused := &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
	if !errors.Is(classifyStartupError(ctx, refused), retry.ErrPreDispatchTransient) {
		t.Fatal("confirmed refused dial should be retryable")
	}
	for _, failure := range []error{io.EOF, io.ErrUnexpectedEOF, syscall.EPIPE, syscall.ECONNRESET, syscall.ECONNREFUSED, context.DeadlineExceeded,
		&net.OpError{Op: "read", Err: syscall.ECONNREFUSED},
		&net.OpError{Op: "dial", Err: syscall.ECONNRESET},
	} {
		if errors.Is(classifyStartupError(ctx, failure), retry.ErrPreDispatchTransient) {
			t.Errorf("ambiguous startup failure was marked retryable: %v", failure)
		}
	}
}

func TestFrameReaderRejectsOversizedFrame(t *testing.T) {
	reader := newFrameReader(strings.NewReader(strings.Repeat("x", 9)+"\n"), 8)
	if _, err := io.ReadAll(reader); !errors.Is(err, ErrFrameLimit) {
		t.Fatalf("oversized frame error = %v, want ErrFrameLimit", err)
	}
}

func FuzzGatewayFrameReader(f *testing.F) {
	for _, seed := range []string{"{}\n", "\n", strings.Repeat("x", 32) + "\n", "{\"jsonrpc\":\"2.0\"}"} {
		f.Add(seed, uint8(16))
	}
	f.Fuzz(func(t *testing.T, raw string, rawLimit uint8) {
		if len(raw) > 1<<16 {
			t.Skip()
		}
		limit := int(rawLimit)
		if limit == 0 {
			limit = 1
		}
		r := newFrameReader(strings.NewReader(raw), limit)
		data, err := io.ReadAll(r)
		for _, frame := range strings.Split(string(data), "\n") {
			if frame != "" && len(frame)+1 > limit {
				t.Fatalf("accepted frame of %d bytes with limit %d", len(frame)+1, limit)
			}
		}
		if err != nil && !errors.Is(err, ErrFrameLimit) && !errors.Is(err, io.EOF) {
			t.Fatalf("unexpected frame reader error: %v", err)
		}
	})
}

func TestRuntimeEnvironmentPreservesSelectedRecallDockDataDirectory(t *testing.T) {
	t.Setenv("RECALLDOCK_DATA_DIR", filepath.Join(t.TempDir(), "selected-data"))

	env, err := (Runtime{}).Environment()
	if err != nil {
		t.Fatal(err)
	}
	want := "RECALLDOCK_DATA_DIR=" + os.Getenv("RECALLDOCK_DATA_DIR")
	for _, entry := range env {
		if entry == want {
			return
		}
	}
	t.Fatalf("backend environment omitted selected data directory %q", want)
}

func TestConnectReportsStdioLaunchCause(t *testing.T) {
	rt := Runtime{Type: "stdio", Command: filepath.Join(t.TempDir(), "missing-backend"), CWD: t.TempDir()}
	_, err := connect(t.Context(), rt, t.TempDir())
	if err == nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("connect error = %v, want wrapped ErrUnavailable", err)
	}
	if !strings.Contains(err.Error(), "start stdio backend") || !strings.Contains(err.Error(), filepath.Base(rt.Command)) {
		t.Fatalf("connect error omitted concrete launch cause: %v", err)
	}
}

func TestConnectReportsMCPInitializeCause(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := connect(ctx, backendRuntime(t, "exit_before_init"), t.TempDir())
	if err == nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("connect error = %v, want wrapped ErrUnavailable", err)
	}
	if !strings.Contains(err.Error(), "MCP initialize") || !strings.Contains(err.Error(), "transport closed") {
		t.Fatalf("connect error omitted initialize failure cause: %v", err)
	}
}

func TestDiscoverRecallDockBackendUsesSelectedDataDirectory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping CLI subprocess test in -short mode")
	}
	work := t.TempDir()
	bin := filepath.Join(work, "recalldock")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", bin, "./cmd/recalldock")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build RecallDock backend: %v\n%s", err, out)
	}

	home, dataDir, root := filepath.Join(work, "home"), filepath.Join(work, "data"), filepath.Join(work, "project-root")
	for _, dir := range []string{home, dataDir, root} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("RECALLDOCK_DATA_DIR", dataDir)
	s, err := store.New(store.Config{DataDir: dataDir})
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.CreateRegisteredProject("gateway-discover-project")
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	if _, err := s.BindProjectRoot(project.ID, root); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rt := Runtime{Type: "stdio", Command: bin, Args: []string{"mcp", "--tools=agent", "--project", project.ID}, CWD: root, Env: map[string]string{"HOME": home}}
	conn, err := connect(ctx, rt, root)
	if err != nil {
		t.Fatalf("discover backend with selected project: %v", err)
	}
	defer conn.Close()
	tools, err := conn.Tools(ctx)
	if err != nil || len(tools) == 0 {
		t.Fatalf("MCP tools/list: tools=%d err=%v", len(tools), err)
	}
	result, err := conn.Call(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "mem_current_project", Arguments: map[string]any{}}})
	if err != nil || result == nil || result.IsError || len(result.Content) == 0 {
		t.Fatalf("MCP mem_current_project: result=%+v err=%v", result, err)
	}
	text, ok := mcp.AsTextContent(result.Content[0])
	if !ok || !strings.Contains(text.Text, project.ID) {
		t.Fatalf("backend used a different project store: result=%+v", result.Content[0])
	}
}

func TestBackendProcess(t *testing.T) {
	mode := os.Getenv("RECALLDOCK_GATEWAY_TEST_BACKEND")
	if mode == "" {
		return
	}
	if mode == "oversize" {
		_, _ = os.Stdout.WriteString(strings.Repeat("x", FrameLimit+1))
		os.Exit(0)
	}
	if mode == "hang" {
		for {
			time.Sleep(time.Hour)
		}
	}
	if mode == "exit_before_init" {
		os.Exit(7)
	}
	if mode == "gated" {
		// Wait for the test to release this backend by creating the sentinel
		// file. This lets a test hold a connect in flight for exactly as long as
		// it needs, then let it succeed, without a timing assumption.
		gate := os.Getenv("RECALLDOCK_GATEWAY_TEST_GATE")
		if marker := os.Getenv("RECALLDOCK_GATEWAY_TEST_STARTED"); marker != "" {
			if f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600); err == nil {
				_, _ = f.WriteString("started\n")
				_ = f.Close()
			}
		}
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(gate); err == nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	s := server.NewMCPServer("synthetic", "1", server.WithToolCapabilities(true))
	echoTool := mcp.NewTool("echo", mcp.WithString("message"))
	if mode == "schema_v2" {
		echoTool = mcp.NewTool("echo", mcp.WithString("message"), mcp.WithString("extra_v2"))
	}
	s.AddTool(echoTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if mode == "exit_on_call" {
			os.Exit(0)
		}
		if req.GetString("message", "") == "wait" {
			if marker := os.Getenv("RECALLDOCK_GATEWAY_TEST_STARTED"); marker != "" {
				if f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600); err == nil {
					_, _ = f.WriteString("started\n")
					_ = f.Close()
				}
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
		return mcp.NewToolResultText(req.GetString("message", "")), nil
	})
	s.AddTool(mcp.NewTool("image"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{mcp.ImageContent{Type: "image", Data: "c3ludGhldGlj", MIMEType: "image/png"}}, IsError: true, StructuredContent: map[string]any{"synthetic": true}}, nil
	})
	if mode == "stderr" {
		go func() {
			for i := 0; i < 512; i++ {
				_, _ = os.Stderr.WriteString(strings.Repeat("test diagnostic ", 512))
			}
		}()
	}
	_ = server.NewStdioServer(s).Listen(context.Background(), os.Stdin, os.Stdout)
	os.Exit(0)
}

// backendWorkDir returns a working directory for a synthetic backend child
// process.
//
// It deliberately does NOT use t.TempDir(). On Windows a backend child keeps a
// handle on its working directory for a short, unsynchronizable window after it
// terminates, and testing.TempDir turns the resulting RemoveAll collision into a
// test failure ("The process cannot access the file because it is being used by
// another process"). That is a teardown artefact of the fixture, not behaviour
// under test, and no amount of sleeping makes it deterministic. The directory is
// therefore created and released by this helper on a best-effort basis: losing an
// empty temp directory is harmless, failing a test that already passed is not.
func backendWorkDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "rd-backend-cwd-")
	if err != nil {
		t.Fatalf("create backend working directory: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func backendRuntime(t *testing.T, mode string) Runtime {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Runtime{Type: "stdio", Command: executable, Args: []string{"-test.run=^TestBackendProcess$"}, CWD: backendWorkDir(t), Env: map[string]string{"RECALLDOCK_GATEWAY_TEST_BACKEND": mode}}
}

func TestConnectionProcessLifecycleAndNativeResults(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := connect(ctx, backendRuntime(t, "stderr"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	tools, err := c.Tools(ctx)
	if err != nil || len(tools) != 2 {
		t.Fatalf("tools: %d %v", len(tools), err)
	}
	result, err := c.Call(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "image", Arguments: map[string]any{}}})
	if err != nil || !result.IsError || result.StructuredContent == nil {
		t.Fatalf("result semantics lost: %+v %v", result, err)
	}
	if _, ok := result.Content[0].(mcp.ImageContent); !ok {
		t.Fatalf("image replaced by text: %T", result.Content[0])
	}
	started := time.Now()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if time.Since(started) > 3*time.Second {
		t.Fatal("close was not bounded")
	}
	if c.Alive() {
		t.Fatal("closed backend still alive")
	}
	if err := c.Close(); err != nil {
		t.Fatal("close is not idempotent")
	}
}

func TestBackendCommandUsesDeclaredPath(t *testing.T) {
	rt := backendRuntime(t, "normal")
	bin := t.TempDir()
	if runtime.GOOS == "windows" {
		body, err := os.ReadFile(rt.Command)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "gateway-test-backend.exe"), body, 0700); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Symlink(rt.Command, filepath.Join(bin, "gateway-test-backend")); err != nil {
		t.Fatal(err)
	}
	rt.Command = "gateway-test-backend"
	rt.Env["PATH"] = bin
	t.Setenv("PATH", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := connect(ctx, rt, t.TempDir())
	if err != nil {
		t.Fatalf("declared backend PATH ignored: %v", err)
	}
	defer c.Close()
	if tools, err := c.Tools(ctx); err != nil || len(tools) != 2 {
		t.Fatalf("backend unavailable: %v", err)
	}
	// Never resolve an implicit current-directory command, even if executable.
	rt.Env["PATH"] = "."
	if c, err := connect(ctx, rt, bin); err == nil {
		c.Close()
		t.Fatal("implicit cwd command accepted")
	}
}

func TestConnectionTimeoutAndOversizedFrame(t *testing.T) {
	for _, mode := range []string{"hang", "oversize"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			defer cancel()
			start := time.Now()
			c, err := connect(ctx, backendRuntime(t, mode), t.TempDir())
			if c != nil {
				c.Close()
			}
			if err == nil || time.Since(start) > 3*time.Second {
				t.Fatalf("unbounded failed initialization: %v", err)
			}
		})
	}
}

func TestBoundedLinesRejectsOversize(t *testing.T) {
	r := newFrameReader(strings.NewReader("{}\n"+strings.Repeat("x", 17)), 16)
	buf := make([]byte, 64)
	n, err := r.Read(buf)
	if n != 3 || err != nil {
		t.Fatalf("first frame: %d %v", n, err)
	}
	if _, err := r.Read(buf); !errors.Is(err, ErrFrameLimit) {
		t.Fatalf("oversize accepted: %v", err)
	}
}

func TestLoopbackHTTPAndSSEKeepNativeResults(t *testing.T) {
	for _, kind := range []string{"http", "sse"} {
		t.Run(kind, func(t *testing.T) {
			api := server.NewMCPServer("synthetic", "1", server.WithToolCapabilities(false))
			api.AddTool(mcp.NewTool("echo"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("synthetic"), nil
			})
			var remote *httptest.Server
			suffix := ""
			if kind == "http" {
				remote = httptest.NewServer(server.NewStreamableHTTPServer(api))
			} else {
				remote = httptest.NewServer(server.NewSSEServer(api))
				suffix = "/sse"
			}
			defer remote.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			c, err := connect(ctx, Runtime{Type: kind, URL: remote.URL + suffix}, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			tools, err := c.Tools(ctx)
			if err != nil || len(tools) != 1 {
				t.Fatalf("discovery: %v", err)
			}
			r, err := c.Call(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "echo", Arguments: map[string]any{}}})
			if err != nil || r.IsError {
				t.Fatalf("call: %+v %v", r, err)
			}
		})
	}
}

func TestRuntimeConfigFixtureIsExternalToProcessDirectory(t *testing.T) {
	r := backendRuntime(t, "normal")
	if !filepath.IsAbs(r.CWD) || r.Command == "" {
		t.Fatal("unsafe test setup")
	}
	b, err := json.Marshal(r)
	if err != nil || len(b) == 0 {
		t.Fatal(err)
	}
}
