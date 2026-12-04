package privacy_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/privacy"
)

func TestP1WindowsSlashCaseNormalizationAllowlistAndWarnDedup(t *testing.T) {
	// 1. Backslash + mixed-case protected paths MUST match with exact UTF-8 byte offsets!
	winText := `前缀İ说明: reading C:\Users\Alice\.SSH\id_rsa and D:\Repo\.RECALLDOCK\GUARDS.JSON now`
	findings, reason, err := privacy.ScanText(context.Background(), winText, privacy.ScanOptions{})
	if err != nil || reason != "OK" {
		t.Fatalf("ScanText failed: %v %s", err, reason)
	}
	if len(findings) < 2 {
		t.Fatalf("expected Windows backslash protected paths (.SSH & .RECALLDOCK/GUARDS.JSON) to be detected, got %+v", findings)
	}
	for _, f := range findings {
		slice := winText[f.Start:f.End]
		if !strings.Contains(strings.ToLower(slice), "ssh") && !strings.Contains(strings.ToLower(slice), "guards.json") {
			t.Fatalf("byte offset drift on multibyte UTF-8 + Windows path! slice=%q", slice)
		}
	}

	// 2. AllowPrefixes (`sk-test-`, `example_`) suppress synthetic test keys while real secrets still fire!
	synthAndReal := "testKey=sk-test-1234567890abcdefghijklmnop realKey=sk-live-RealProdKey9876543210ABCDEF"
	fAllow, _, err := privacy.ScanText(context.Background(), synthAndReal, privacy.ScanOptions{
		AllowPrefixes: []string{"sk-test-", "example_"},
	})
	if err != nil || len(fAllow) != 1 || !strings.Contains(synthAndReal[fAllow[0].Start:fAllow[0].End], "sk-live-") {
		t.Fatalf("expected sk-test- suppressed and sk-live- caught, got %+v", fAllow)
	}

	// 3. MatchAllowlistPath unifies `\` and `/` and case-normalizes, NEVER matching guards.json
	patterns := []string{"testdata/**", "**/*_test.go"}
	if !privacy.MatchAllowlistPath(`C:\Repo\internal\foo\Bar_Test.GO`, `C:\Repo`, patterns) {
		t.Fatal("expected Windows mixed-case *_test.go to match allowlist")
	}
	if !privacy.MatchAllowlistPath(`/repo/testdata/fixtures/sample.json`, `/repo`, patterns) {
		t.Fatal("expected testdata/** to match allowlist")
	}
	if privacy.MatchAllowlistPath(`/home/alice/.recalldock/guards.json`, `/home/alice`, []string{"**/*.json"}) {
		t.Fatal("guards.json must NEVER match allowlist")
	}

	// 4. WarnDeduplicator cools down per (session, rule_id, target_path) across short-lived process restarts & stores ZERO plaintext!
	dataDir := t.TempDir()
	d1 := privacy.NewWarnDeduplicator(dataDir, 10*time.Minute)
	n1 := d1.FilterUnseenRules("claude:s1", "/repo/pkg/client.go", []string{"sk_api_token", "email_address"})
	if len(n1) != 2 {
		t.Fatalf("expected 2 unseen rules on first call, got %v", n1)
	}
	// Simulate next short-lived CLI hook invocation reading persisted cooldown state:
	d2 := privacy.NewWarnDeduplicator(dataDir, 10*time.Minute)
	n2 := d2.FilterUnseenRules("claude:s1", `/REPO\pkg\CLIENT.go`, []string{"sk_api_token", "email_address"})
	if len(n2) != 0 {
		t.Fatalf("expected 0 rules during cooldown for normalized same target path, got %v", n2)
	}
	// Different target file still warns once!
	n3 := d2.FilterUnseenRules("claude:s1", "/repo/pkg/other.go", []string{"sk_api_token"})
	if len(n3) != 1 {
		t.Fatalf("expected 1 rule on distinct target path, got %v", n3)
	}
	// Inspect on-disk warn file to prove ZERO target path or secret plaintext is persisted!
	_ = filepath.Walk(dataDir, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			raw, _ := os.ReadFile(p)
			if strings.Contains(string(raw), "client.go") || strings.Contains(string(raw), "claude:s1") {
				t.Fatalf("warn dedup file leaked raw session/path: %s", string(raw))
			}
		}
		return nil
	})

	// 5. Training admission policy remains unconditionally strict even when runtime RECALLDOCK_GUARDS=off!
	t.Setenv("RECALLDOCK_GUARDS", "off")
	verdict := privacy.EvaluateTrainingAdmission(privacy.TrainingSource{
		ScopeID:              "s1",
		Path:                 "/repo/.env",
		ExplicitlyAuthorized: true,
		IsOfflineLocal:       true,
	}, nil)
	if verdict.Decision != privacy.TrainingDenyPrivate {
		t.Fatalf("training admission must NEVER weaken when runtime outbound switch is off: %+v", verdict)
	}
}
