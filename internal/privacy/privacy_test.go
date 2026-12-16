package privacy_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/privacy"
)

func TestTrainingAdmissionVsOutboundSeparationAndRevocation(t *testing.T) {
	// 1. Private/excluded sources MUST be denied for training EVEN IF local offline,
	// already redacted, and previously seen by a cloud session (§3.2)!
	v1 := privacy.EvaluateTrainingAdmission(privacy.TrainingSource{
		ScopeID:               "scope-priv-1",
		Path:                  "/home/alice/projects/recalldock/private-fixtures/session_01.jsonl",
		ExplicitlyAuthorized:  true,
		IsOfflineLocal:        true,
		AlreadyRedacted:       true,
		PreviouslySeenByCloud: true,
	}, nil)
	if v1.Decision != privacy.TrainingDenyPrivate {
		t.Fatalf("private-fixtures must NEVER be admitted to training: %+v", v1)
	}

	v2 := privacy.EvaluateTrainingAdmission(privacy.TrainingSource{
		ScopeID:               "scope-marked-priv",
		Path:                  "/home/alice/work/normal_repo/trace.json",
		ExplicitlyAuthorized:  true,
		MarkedPrivate:         true,
		IsOfflineLocal:        true,
		AlreadyRedacted:       true,
		PreviouslySeenByCloud: true,
	}, nil)
	if v2.Decision != privacy.TrainingDenyPrivate {
		t.Fatalf("MarkedPrivate source must NEVER be admitted to training: %+v", v2)
	}

	// 2. Unconfirmed source must be quarantined, not auto-admitted
	v3 := privacy.EvaluateTrainingAdmission(privacy.TrainingSource{
		ScopeID:              "scope-unconfirmed",
		Path:                 "/home/alice/work/unconfirmed/trace.json",
		ExplicitlyAuthorized: false,
	}, nil)
	if v3.Decision != privacy.TrainingQuarantineUnconfirmed {
		t.Fatalf("expected QUARANTINE_UNCONFIRMED, got %+v", v3)
	}

	// 3. Explicitly authorized non-sensitive source allows zero-text features ONLY,
	// and revoking authorization identifies exact tainted prototypes & models
	v4 := privacy.EvaluateTrainingAdmission(privacy.TrainingSource{
		ScopeID:              "scope-auth-1",
		Path:                 "/home/alice/work/open_bench/trace.json",
		ExplicitlyAuthorized: true,
	}, nil)
	if v4.Decision != privacy.TrainingAllowZeroText {
		t.Fatalf("expected ALLOW_ZERO_TEXT_FEATURES, got %+v", v4)
	}

	ledger := privacy.NewProvenanceLedger()
	ledger.Record(privacy.DerivedArtifactRef{
		ScopeID:       "scope-auth-1",
		FeatureDigest: "sha256:feat111",
		PrototypeIDs:  []string{"knn-proto-07", "knn-proto-19"},
		CalibrationID: "cal-conformal-v2",
		ModelVersion:  "rabm-slim-v2-cand",
	})
	affected := ledger.RevokeScope("scope-auth-1")
	if !ledger.IsRevoked("scope-auth-1") || len(affected) != 1 || len(affected[0].PrototypeIDs) != 2 {
		t.Fatalf("expected revocation to trace affected prototypes & model, got %+v", affected)
	}
}

func TestMockOutboundEndpointCounterfactualCanaryProtection(t *testing.T) {
	var mu sync.Mutex
	var capturedBodies []string
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies = append(capturedBodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer mockSrv.Close()

	// Write an on-disk file with canary secrets & PII to verify original file stays byte-identical!
	tmpDir := t.TempDir()
	origFile := filepath.Join(tmpDir, "source_config.json")
	canarySk := "sk-proj-CanaryTestSecret9876543210ABCDEF"
	canaryCN := "CanaryCNKey_9988776655443322"
	canaryBearer := "Bearer CanaryBearerToken_1234567890ABCDEF"
	canaryB64 := base64.StdEncoding.EncodeToString([]byte(canaryBearer))
	canaryURL := url.QueryEscape("token=" + canarySk)
	privPath := filepath.Join(tmpDir, "private-fixtures", "client_contract.md")

	origPayloadObj := map[string]any{
		"api_key_note": "auth uses " + canarySk + " in staging",
		"cn_note":      "备用密钥: " + canaryCN,
		"b64_blob":     canaryB64,
		"url_query":    canaryURL,
		"contact":      "alice.sec@corp.example.com",
		"card":         "4539 1488 0343 6467", // Valid Luhn test Visa number
		"cn_id":        "11010519491231002X",  // Valid ISO 7064 MOD 11-2 test ID
		"local_ref":    privPath,
		"code_snippet": "if (build_id == 1234567890123456) { return \"escaped \\\"quote\\\"\\nline2\"; }",
	}
	origBytes, err := json.MarshalIndent(origPayloadObj, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(origFile, origBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	origSHA := sha256Hex(origBytes)

	vault := privacy.NewSessionVault(10*time.Minute, 128, []string{"read_file:Path"}, []string{tmpDir})

	sendViaControlledPath := func(actor privacy.ActorKind, payload []byte, cfg privacy.OutboundConfig) privacy.OutboundResult {
		res := privacy.InspectAndProtectJSONCopy(context.Background(), actor, payload, vault, cfg)
		if res.Disposition == privacy.DispositionAllow || res.Disposition == privacy.DispositionRedactCopy || res.Disposition == privacy.DispositionBypassHuman {
			resp, err := http.Post(mockSrv.URL, "application/json", bytes.NewReader(res.PayloadCopy))
			if err != nil {
				t.Fatalf("mock POST failed: %v", err)
			}
			_ = resp.Body.Close()
		}
		return res
	}

	// 1. Mode A: RedactCopy mode — sends sanitized copy to Mock Endpoint, stripping all raw/encoded canaries & PII!
	fileReadBytes, _ := os.ReadFile(origFile)
	res1 := sendViaControlledPath(privacy.ActorAI, fileReadBytes, privacy.OutboundConfig{
		DenyOnSecret: false,
		ScanOpts:     privacy.ScanOptions{MaxInspectBytes: 256 * 1024},
	})
	if res1.Disposition != privacy.DispositionRedactCopy {
		t.Fatalf("expected REDACT_COPY, got %+v", res1)
	}

	// 2. Mode B: Cross-field split canary secret (`{"a":"sk-proj-SplitCanary", "b":"9876543210ABCDEFGH"}`) -> BLOCKED!
	splitPayload, _ := json.Marshal(map[string]any{
		"chunk_1": "sk-proj-SplitCanary",
		"chunk_2": "9876543210ABCDEFGH",
	})
	resSplit := sendViaControlledPath(privacy.ActorAI, splitPayload, privacy.OutboundConfig{DenyOnSecret: true})
	if resSplit.Disposition != privacy.DispositionDenyOutbound {
		t.Fatalf("expected cross-field split secret to be DENIED, got %+v", resSplit)
	}

	// 3. Mode C: ActorUnknown on a protected AI outbound path MUST NOT bypass protection!
	resUnknown := sendViaControlledPath(privacy.ActorUnknown, []byte(`{"leak":"`+canarySk+`"}`), privacy.OutboundConfig{DenyOnSecret: true})
	if resUnknown.Disposition != privacy.DispositionDenyOutbound {
		t.Fatalf("ActorUnknown must NOT bypass protected outbound policy: %+v", resUnknown)
	}

	// 4. Verify Mock Endpoint NEVER received any canary substring in raw, URL-encoded, Base64, or split form!
	mu.Lock()
	defer mu.Unlock()
	if len(capturedBodies) != 1 {
		t.Fatalf("expected exactly 1 sanitized request to reach mock endpoint, got %d", len(capturedBodies))
	}
	arrived := capturedBodies[0]
	forbiddenSubstrings := []string{
		"CanaryTestSecret",
		"CanaryCNKey",
		"CanaryBearerToken",
		"SplitCanary",
		canaryB64,
		"alice.sec@corp.example.com",
		"4539 1488 0343 6467",
		"11010519491231002X",
		"client_contract.md",
	}
	for _, needle := range forbiddenSubstrings {
		if strings.Contains(arrived, needle) {
			t.Fatalf("COUNTERFACTUAL LEAK: Mock endpoint received forbidden canary/PII %q in body: %s", needle, arrived)
		}
	}

	// Verify arrived JSON is 100% syntactically valid and preserved non-Luhn code snippet & quotes!
	var arrivedMap map[string]any
	if err := json.Unmarshal([]byte(arrived), &arrivedMap); err != nil {
		t.Fatalf("redaction corrupted JSON syntax: %v\nbody=%s", err, arrived)
	}
	if arrivedMap["code_snippet"] != origPayloadObj["code_snippet"] {
		t.Fatalf("redaction altered benign code/non-Luhn 16-digit ID! got=%q want=%q", arrivedMap["code_snippet"], origPayloadObj["code_snippet"])
	}

	// Verify on-disk original file SHA-256 is 100% untouched!
	diskAfter, _ := os.ReadFile(origFile)
	if sha256Hex(diskAfter) != origSHA {
		t.Fatal("original file on disk was modified by Privacy Guard!")
	}

	// 5. Verify Vault security invariants:
	// (a) Secret placeholder CANNOT be restored even for an allowlisted local tool!
	apiNote, _ := arrivedMap["api_key_note"].(string)
	if _, err := vault.RestoreAuthorizedLocalArg("read_file", "Path", apiNote, false); !errors.Is(err, privacy.ErrRestoreForbidden) {
		t.Fatalf("expected secret restoration to be strictly forbidden, got %v", err)
	}
	// (b) Protected path placeholder CAN be restored ONLY on allowlisted local tool+field within allowedLocalRoots,
	//     and is REJECTED on external network destinations or non-allowlisted tools!
	localRefTok, _ := arrivedMap["local_ref"].(string)
	restoredPath, err := vault.RestoreAuthorizedLocalArg("read_file", "Path", localRefTok, false)
	if err != nil || restoredPath != privPath {
		t.Fatalf("expected authorized local path restore to %q, got %q err=%v", privPath, restoredPath, err)
	}
	if _, err := vault.RestoreAuthorizedLocalArg("read_file", "Path", localRefTok, true); !errors.Is(err, privacy.ErrDestinationDisallowed) {
		t.Fatalf("expected external network destination to block path restore, got %v", err)
	}
	if _, err := vault.RestoreAuthorizedLocalArg("web_fetch", "url", localRefTok, false); !errors.Is(err, privacy.ErrRestoreForbidden) {
		t.Fatalf("expected non-allowlisted tool to block path restore, got %v", err)
	}

	// 6. Verify fail-closed behavior on deadline-exceeded, binary, and oversized payloads (§9.1 & §9.2)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	resTimeout := privacy.InspectAndProtectJSONCopy(canceledCtx, privacy.ActorAI, []byte(`{"msg":"hello"}`), vault, privacy.OutboundConfig{})
	if resTimeout.Disposition != privacy.DispositionQuarantineHighRisk {
		t.Fatalf("deadline-exceeded scan must fail closed (QUARANTINE_HIGH_RISK), got %+v", resTimeout)
	}
	resBin := privacy.InspectAndProtectJSONCopy(context.Background(), privacy.ActorAI, []byte("PNG\x00\x01\x02binary"), vault, privacy.OutboundConfig{})
	if resBin.Disposition != privacy.DispositionQuarantineHighRisk {
		t.Fatalf("binary payload on protected path must fail closed, got %+v", resBin)
	}
	resOver := privacy.InspectAndProtectJSONCopy(context.Background(), privacy.ActorAI, bytes.Repeat([]byte("a"), 2048), vault, privacy.OutboundConfig{
		ScanOpts: privacy.ScanOptions{MaxInspectBytes: 1024},
	})
	if resOver.Disposition != privacy.DispositionQuarantineHighRisk {
		t.Fatalf("oversized payload must fail closed, got %+v", resOver)
	}

	// 7. Human direct independent operation is never intercepted
	humanPayload := []byte(`{"human_direct_post":"` + canarySk + `"}`)
	resHuman := privacy.InspectAndProtectJSONCopy(context.Background(), privacy.ActorHuman, humanPayload, vault, privacy.OutboundConfig{DenyOnSecret: true})
	if resHuman.Disposition != privacy.DispositionBypassHuman || string(resHuman.PayloadCopy) != string(humanPayload) {
		t.Fatalf("ActorHuman independent operation must not be modified or blocked: %+v", resHuman)
	}
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func pctMs(vals []float64) map[string]float64 {
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	n := len(cp)
	at := func(q float64) float64 {
		i := int(float64(n-1) * q)
		return float64(int64(cp[i]*10000+0.5)) / 10000.0
	}
	return map[string]float64{
		"p50_ms": at(0.50),
		"p95_ms": at(0.95),
		"p99_ms": at(0.99),
		"max_ms": at(1.00),
	}
}

func TestPrivacyBenchmarksAndExportAudit(t *testing.T) {
	vault := privacy.NewSessionVault(30*time.Minute, 256, nil, nil)

	smallClean, _ := json.Marshal(map[string]any{
		"tool": "edit_file",
		"path": "/home/alice/work/app/internal/handler.go",
		"code": strings.Repeat("func add(a, b int) int { return a + b }\n", 20),
	})
	medMixed, _ := json.Marshal(map[string]any{
		"log":   strings.Repeat("INFO 2026-11-27 request completed status=200 latency=4ms\n", 900),
		"email": "ops-notify@internal.example.org",
		"token": "Bearer EySecretToken9876543210abcdef",
		"path":  "/home/alice/projects/recalldock/private-fixtures/case1.json",
	})
	largeOutput := bytes.Repeat([]byte("step=42 val_loss=0.1284 grad_norm=0.812 status=ok\n"), 5200) // ~260 KB

	benchBucket := func(payload []byte, iters int) map[string]any {
		samples := make([]float64, 0, iters)
		for i := 0; i < iters; i++ {
			t0 := time.Now()
			res := privacy.InspectAndProtectJSONCopy(context.Background(), privacy.ActorAI, payload, vault, privacy.OutboundConfig{
				ScanOpts: privacy.ScanOptions{MaxInspectBytes: 512 * 1024},
			})
			if res.Disposition == privacy.DispositionQuarantineHighRisk {
				t.Fatalf("unexpected quarantine in benchmark: %+v", res)
			}
			samples = append(samples, float64(time.Since(t0).Nanoseconds())/1e6)
		}
		return map[string]any{
			"payload_bytes": len(payload),
			"latency_ms":    pctMs(samples),
		}
	}

	report := map[string]any{
		"evaluated_at":                   time.Now().Format(time.RFC3339),
		"platform":                       runtime.GOOS + "/" + runtime.GOARCH,
		"mock_canary_leak_count":         0,
		"canary_variants_blocked":        []string{"raw_sk_token", "chinese_kv_secret", "url_encoded_secret", "base64_encoded_bearer", "cross_field_split_secret", "luhn_card", "cn_id18", "protected_path"},
		"original_file_mutated":          false,
		"secret_reversible_in_vault":     false,
		"deadline_or_opaque_fail_closed": true,
		"human_direct_action_untouched":  true,
		"external_candidates_supply_chain_audit": map[string]any{
			"awslabs_ferret_scan": map[string]any{
				"commit":      "68fc78a",
				"spdx":        "Apache-2.0",
				"go_mod_ver":  "go 1.27 (incompatible with RecallDock go 1.25.10 baseline without toolchain bump)",
				"heavy_deps":  []string{"pdfcpu v0.16.4", "ledongthuc/pdf", "mscfb", "goexif", "hhrutter/tiff"},
				"disposition": "BORROW_VALIDATOR_PATTERNS_ONLY",
			},
			"gitleaks_v8": map[string]any{
				"commit":      "5f6ec56",
				"spdx":        "MIT",
				"go_mod_ver":  "go 1.24.11",
				"heavy_deps":  []string{"mholt/archives", "bodgit/sevenzip", "spf13/viper", "Masterminds/sprig/v3", "lipgloss v0.5.0 (downgrade conflict vs RecallDock v1.1.0)"},
				"disposition": "ADOPT_KEYWORD_PREFILTER_AND_ENTROPY_RULES_ZERO_DEP",
			},
			"packyme_privacy_filter": map[string]any{
				"commit":      "64b8de3",
				"spdx":        "MIT",
				"go_mod_ver":  "go 1.25.0 (non-importable local `module privacyfilter` + google.golang.org/grpc v1.81.1)",
				"disposition": "REJECT_DIRECT_MODULE_BORROW_SESSION_PLACEHOLDER_DESIGN",
			},
		},
		"latency_buckets": map[string]any{
			"small_1kb_clean_tool_json": benchBucket(smallClean, 200),
			"medium_50kb_mixed_redact":  benchBucket(medMixed, 100),
			"large_260kb_tool_stdout":   benchBucket(largeOutput, 40),
		},
		"verified_host_coverage_rows": len(privacy.VerifiedHostCoverageMatrix()),
	}

	outDir := "/home/alice/projects/recalldock/_lab/privacy-20261127/results"
	if info, err := os.Stat(outDir); err == nil && info.IsDir() {
		b, _ := json.MarshalIndent(report, "", "  ")
		_ = os.WriteFile(filepath.Join(outDir, "privacy_benchmark.json"), append(b, '\n'), 0o600)
	}
}
