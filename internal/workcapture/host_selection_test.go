package workcapture

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNormalizeLocateHost(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "", want: HostAuto},
		{in: "   ", want: HostAuto},
		{in: "AUTO", want: HostAuto},
		{in: "  Codex ", want: HostCodex},
		{in: "Claude-Code", want: HostClaudeCode},
		{in: "DSH", want: HostDSH},
		{in: "Antigravity", want: HostAntigravity},
		{in: " cursor ", want: "cursor"},
	}
	for _, tc := range cases {
		if got := normalizeLocateHost(tc.in); got != tc.want {
			t.Errorf("normalizeLocateHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestInferHostFromSessionPathCounterexamples(t *testing.T) {
	cases := []struct {
		name string
		path string
		want string
	}{
		{
			name: "dsh zstd linux",
			path: "/home/dev/.dsh/sessions/--proj--/sess-1/session.v4.jsonl.zstd",
			want: HostDSH,
		},
		{
			name: "dsh zstd windows uppercase",
			path: `C:\Users\dev\.dsh\sessions\--proj--\sess-1\SESSION.V4.JSONL.ZSTD`,
			want: HostDSH,
		},
		{
			name: "claude projects linux",
			path: "/home/dev/.claude/projects/-home-dev-proj/abc.jsonl",
			want: HostClaudeCode,
		},
		{
			name: "claude projects windows",
			path: `C:\Users\dev\.claude\projects\-c-proj\abc.jsonl`,
			want: HostClaudeCode,
		},
		{
			name: "codex sessions dir",
			path: "/home/dev/.codex/sessions/2026/12/14/session.jsonl",
			want: HostCodex,
		},
		{
			name: "codex rollout basename",
			path: "/tmp/exports/rollout-2026-12-14-abc.jsonl",
			want: HostCodex,
		},
		{
			name: "antigravity default transcript",
			path: "/home/dev/.gemini/antigravity-cli/brain/cid-1/.system_generated/logs/transcript.jsonl",
			want: HostAntigravity,
		},
		// Counterexamples: look-alike paths that must NOT be misclassified.
		{
			name: "counterexample rollout in parent dir not basename",
			path: "/tmp/rollout-backup/transcript.jsonl",
			want: HostAntigravity,
		},
		{
			name: "counterexample claude projects-backup missing slash",
			path: "/home/dev/.claude/projects-backup/abc.jsonl",
			want: HostAntigravity,
		},
		{
			name: "counterexample dsh zstd backup suffix",
			path: "/home/dev/.dsh/sessions/--proj--/sess-1/session.v4.jsonl.zstd.bak",
			want: HostAntigravity,
		},
		{
			name: "counterexample codex sessions-old dir",
			path: "/home/dev/.codex/sessions-old/2026/12/14/custom.jsonl",
			want: HostAntigravity,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := inferHostFromSessionPath(tc.path); got != tc.want {
				t.Errorf("inferHostFromSessionPath(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}

func TestSelectBestAutoLocatedCounterexamples(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	t.Run("empty and all-nil candidates", func(t *testing.T) {
		if got := selectBestAutoLocated(nil); got != nil {
			t.Fatalf("expected nil for empty slice, got %+v", got)
		}
		if got := selectBestAutoLocated([]*LocatedSession{nil, nil}); got != nil {
			t.Fatalf("expected nil for all-nil slice, got %+v", got)
		}
	})

	t.Run("older exact match beats newer ancestor match", func(t *testing.T) {
		newerAncestor := &LocatedSession{
			Host:       HostDSH,
			SessionID:  "dsh-ancestor",
			ModTime:    t0.Add(10 * time.Minute),
			ExactMatch: false,
		}
		olderExact := &LocatedSession{
			Host:       HostCodex,
			SessionID:  "codex-exact",
			ModTime:    t0,
			ExactMatch: true,
		}
		got := selectBestAutoLocated([]*LocatedSession{newerAncestor, olderExact})
		if got == nil || got.Host != HostCodex || got.SessionID != "codex-exact" {
			t.Fatalf("expected older exact match to win over newer ancestor, got %+v", got)
		}
	})

	t.Run("tie on exact and modtime preserves host order", func(t *testing.T) {
		ag := &LocatedSession{Host: HostAntigravity, SessionID: "ag-1", ModTime: t0, ExactMatch: true}
		dsh := &LocatedSession{Host: HostDSH, SessionID: "dsh-1", ModTime: t0, ExactMatch: true}
		got := selectBestAutoLocated([]*LocatedSession{ag, dsh})
		if got == nil || got.Host != HostAntigravity {
			t.Fatalf("expected deterministic tie-break to keep first candidate, got %+v", got)
		}
	})

	t.Run("newer exact match wins over older exact match", func(t *testing.T) {
		ag := &LocatedSession{Host: HostAntigravity, SessionID: "ag-1", ModTime: t0, ExactMatch: true}
		claude := &LocatedSession{Host: HostClaudeCode, SessionID: "claude-1", ModTime: t0.Add(time.Second), ExactMatch: true}
		got := selectBestAutoLocated([]*LocatedSession{ag, claude})
		if got == nil || got.Host != HostClaudeCode {
			t.Fatalf("expected newer exact match to win, got %+v", got)
		}
	})
}

func TestParseLocatedSessionUnsupportedAndNilCounterexamples(t *testing.T) {
	if _, err := parseLocatedSession(nil); err == nil {
		t.Fatal("expected error for nil LocatedSession")
	}
	_, err := parseLocatedSession(&LocatedSession{
		Host: "cursor",
		Path: "/tmp/nonexistent.jsonl",
	})
	if err == nil || !strings.Contains(err.Error(), `unsupported located host "cursor"`) {
		t.Fatalf("expected unsupported located host error, got %v", err)
	}
}

func TestLocateSessionCounterexamples(t *testing.T) {
	ctx := context.Background()
	parentDir := t.TempDir()
	childDir := filepath.Join(parentDir, "service-a")
	if err := os.MkdirAll(childDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canonChild := canonicalPath(childDir)

	agRoot := t.TempDir()
	dshRoot := t.TempDir()
	claudeRoot := t.TempDir()
	codexRoot := t.TempDir()

	// Create a newer DSH session anchored at parentDir (ancestor match, ExactMatch=false).
	dshPath := createDSHFixture(t, dshRoot, "dsh-parent-newer", parentDir, []string{
		`{"type":"user/message","seq":1,"time":1,"data":{"content":[{"type":"text","text":"Parent DSH session"}]}}`,
	})

	// Create an older Codex session anchored directly at childDir (exact match, ExactMatch=true).
	codexDayDir := filepath.Join(codexRoot, "2026", "12", "14")
	if err := os.MkdirAll(codexDayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexPath := filepath.Join(codexDayDir, "rollout-2026-12-14-codex-exact.jsonl")
	codexLines := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"codex-exact-001","cwd":` + mustJSON(childDir) + `,"source":"cli"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Fix child service-a timeout"}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(codexPath, []byte(codexLines), 0o600); err != nil {
		t.Fatal(err)
	}

	older := time.Now().Add(-5 * time.Minute)
	newer := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(codexPath, older, older)
	_ = os.Chtimes(dshPath, newer, newer)

	t.Run("auto prefers older exact codex over newer ancestor dsh", func(t *testing.T) {
		card, err := Capture(ctx, CaptureOptions{
			CWD:               childDir,
			Host:              HostAuto,
			AntigravityDir:    agRoot,
			DSHSessionsDir:    dshRoot,
			ClaudeProjectsDir: claudeRoot,
			CodexSessionsDir:  codexRoot,
		})
		if err != nil {
			t.Fatalf("Capture(HostAuto) failed: %v", err)
		}
		if card.Host != HostCodex || card.SessionID != "codex-exact-001" {
			t.Fatalf("expected HostAuto to prefer older exact Codex session over newer ancestor DSH, got host=%q id=%q", card.Host, card.SessionID)
		}
		if !strings.Contains(card.Rendered, "Fix child service-a timeout") {
			t.Fatalf("expected Codex goal in rendered card, got:\n%s", card.Rendered)
		}
	})

	t.Run("unsupported explicit host fails closed despite valid fixtures", func(t *testing.T) {
		loc, reason := locateSession(ctx, CaptureOptions{
			CWD:               childDir,
			Host:              "cursor",
			AntigravityDir:    agRoot,
			DSHSessionsDir:    dshRoot,
			ClaudeProjectsDir: claudeRoot,
			CodexSessionsDir:  codexRoot,
		}, canonChild)
		if loc != nil {
			t.Fatalf("expected nil session for unsupported host, got %+v", loc)
		}
		if !strings.Contains(reason, `unsupported host "cursor"`) {
			t.Fatalf("expected unsupported host reason, got %q", reason)
		}
	})

	t.Run("missing explicit session path fails without falling back to discovery", func(t *testing.T) {
		loc, reason := locateSession(ctx, CaptureOptions{
			CWD:               childDir,
			Host:              HostAuto,
			SessionPath:       filepath.Join(t.TempDir(), "missing.jsonl"),
			AntigravityDir:    agRoot,
			DSHSessionsDir:    dshRoot,
			ClaudeProjectsDir: claudeRoot,
			CodexSessionsDir:  codexRoot,
		}, canonChild)
		if loc != nil {
			t.Fatalf("expected nil session for missing explicit path, got %+v", loc)
		}
		if !strings.Contains(reason, "explicit session path unreadable") {
			t.Fatalf("expected explicit session path unreadable reason, got %q", reason)
		}
	})

	t.Run("explicit session path respects explicit host override over path heuristic", func(t *testing.T) {
		customPath := filepath.Join(t.TempDir(), "custom-log.jsonl")
		if err := os.WriteFile(customPath, []byte(codexLines), 0o600); err != nil {
			t.Fatal(err)
		}
		loc, reason := locateSession(ctx, CaptureOptions{
			CWD:         childDir,
			Host:        HostCodex,
			SessionPath: customPath,
		}, canonChild)
		if loc == nil || reason != "" {
			t.Fatalf("expected explicit path locate success, got loc=%+v reason=%q", loc, reason)
		}
		if loc.Host != HostCodex {
			t.Fatalf("expected explicit HostCodex override to win over heuristic, got %q", loc.Host)
		}
	})
}
