package verifier_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	body, err := json.Marshal(map[string]any{"contract_id": contract.ID, "digests": recOK.TargetDigests})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if want := "sha256:" + hex.EncodeToString(sum[:]); recOK.ReceiptDigest != want {
		t.Fatalf("receipt must contain the complete SHA-256: got %s want %s", recOK.ReceiptDigest, want)
	}

	// Reconcile continuity store to confirm ACKNOWLEDGED was promoted to VERIFIED
	brief, _, err := continuity.Reconcile(context.Background(), cont, nil, workRoot, "lane-v1")
	if err != nil || brief.PendingVerification != 0 {
		t.Fatalf("expected PendingVerification=0 after contract verification, got %+v %v", brief, err)
	}
}

type failingJournal struct {
	err    error
	ops    []continuity.Record
	failAt int
	calls  int
}

func (j *failingJournal) LoadState(string, string) (continuity.Snapshot, []continuity.Record, []continuity.DiagnosticWarning, error) {
	return continuity.Snapshot{}, j.ops, nil, nil
}

func (j *failingJournal) RecordEvent(_ continuity.Scope, r continuity.Record, durable bool) (continuity.Record, error) {
	j.calls++
	if !durable {
		panic("verification event must be durable")
	}
	if j.calls == j.failAt {
		return continuity.Record{}, j.err
	}
	return r, nil
}

func TestVerifierPersistenceFailureNeverReturnsVerified(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprintf("event_%d", failAt), func(t *testing.T) {
			wantErr := errors.New("synthetic journal persistence failure")
			j := &failingJournal{err: wantErr, failAt: failAt, ops: []continuity.Record{
				{OpID: "op-1", AttemptID: "a1", Kind: continuity.KindSideEffect, State: continuity.StateAcknowledged},
				{OpID: "op-2", AttemptID: "a1", Kind: continuity.KindSideEffect, State: continuity.StateAcknowledged},
			}}
			scope := continuity.Scope{Root: t.TempDir(), Lane: "probe", ExplicitEnrolled: true}
			rec, err := verifier.VerifyOnDemand(context.Background(), j, scope, true, false, &verifier.Contract{ID: "probe"})
			if !errors.Is(err, wantErr) || rec.Status != verifier.StatusUnknown || rec.ReasonCode != "VERIFICATION_PERSISTENCE_FAILED" || rec.ReceiptDigest != "" {
				t.Fatalf("persistence error must be propagated without a success receipt: %+v %v", rec, err)
			}
			if j.calls != failAt {
				t.Fatalf("must stop at first persistence failure: %d calls", j.calls)
			}
		})
	}
}
