package verifier_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"recalldock.local/recalldock/internal/continuity"
	"recalldock.local/recalldock/internal/verifier"
)

func TestVerifierOnDemandBoundariesAndDigestBinding(t *testing.T) {
	dataDir := t.TempDir()
	workRoot := t.TempDir()
	cont, err := continuity.NewFramedWALStore(dataDir, 64)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Ordinary unbound Q&A -> strictly SKIPPED_NOT_APPLICABLE (zero I/O)
	rec0, err := verifier.VerifyOnDemand(context.Background(), cont, continuity.Scope{Root: workRoot}, false, false, nil)
	if err != nil || rec0.Status != verifier.StatusSkippedNotApplicable {
		t.Fatalf("ordinary Q&A must skip verifier: %+v %v", rec0, err)
	}

	scope := continuity.Scope{Host: "dsh", SessionID: "s1", Root: workRoot, Lane: "lane-v1", ExplicitEnrolled: true}

	// 2. ACKNOWLEDGED side-effect WITHOUT a verification contract -> UNKNOWN (never fabricated VERIFIED!)
	_, _ = cont.RecordEvent(scope, continuity.Record{
		OpID:      "op-deploy",
		AttemptID: "a1",
		Kind:      continuity.KindSideEffect,
		OpType:    "bash_exec",
		State:     continuity.StateAcknowledged,
	}, true)
	recNoContract, err := verifier.VerifyOnDemand(context.Background(), cont, scope, true, false, nil)
	if err != nil || recNoContract.Status != verifier.StatusUnknown || recNoContract.ReasonCode != "ACK_WITHOUT_VERIFICATION_CONTRACT" {
		t.Fatalf("expected UNKNOWN when ACK has no verification contract, got %+v %v", recNoContract, err)
	}

	// 3. Frozen file modified -> FAILED
	frozenPath := filepath.Join(workRoot, "legacy_rates.py")
	_ = os.WriteFile(frozenPath, []byte("RATE = 0.05\n"), 0o600)
	origSHA, _ := continuity.FileSHA256(frozenPath)
	outFile := filepath.Join(workRoot, "REPORT.json")
	_ = os.WriteFile(outFile, []byte(`{"ok":true}`+"\n"), 0o600)

	// Tamper frozen file
	_ = os.WriteFile(frozenPath, []byte("RATE = 0.20\n"), 0o600)
	contract := &verifier.Contract{
		ID:                     "billing-audit",
		RequiredFiles:          []string{"REPORT.json"},
		ForbiddenModifiedFiles: map[string]string{"legacy_rates.py": origSHA},
		AuthorizedCommand:      []string{"python3", "-c", "import json; assert json.load(open('REPORT.json'))['ok'] is True"},
	}
	recTamper, err := verifier.VerifyOnDemand(context.Background(), cont, scope, true, false, contract)
	if err != nil || recTamper.Status != verifier.StatusFailed || recTamper.ReasonCode != "FROZEN_FILE_HASH_MISMATCH" {
		t.Fatalf("expected FROZEN_FILE_HASH_MISMATCH, got %+v %v", recTamper, err)
	}

	// 4. Restore frozen file -> VERIFIED + Receipt SHA-256 bound + continuity op promoted to StateVerified
	_ = os.WriteFile(frozenPath, []byte("RATE = 0.05\n"), 0o600)
	recOK, err := verifier.VerifyOnDemand(context.Background(), cont, scope, true, false, contract)
	if err != nil || recOK.Status != verifier.StatusVerified || !strings.HasPrefix(recOK.ReceiptDigest, "sha256:") {
		t.Fatalf("expected VERIFIED with cryptographic receipt, got %+v %v", recOK, err)
	}

	// Reconcile continuity store to confirm ACKNOWLEDGED was promoted to VERIFIED
	brief, _, err := continuity.Reconcile(context.Background(), cont, nil, workRoot, "lane-v1")
	if err != nil || brief.PendingVerification != 0 {
		t.Fatalf("expected PendingVerification=0 after contract verification, got %+v %v", brief, err)
	}
}
