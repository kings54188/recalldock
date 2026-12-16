package retry_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"recalldock.local/recalldock/internal/continuity"
	"recalldock.local/recalldock/internal/retry"
)

func TestSafeRetryEnforcesContinuityResolutionAndTargetTripwire(t *testing.T) {
	g := retry.NewGuard(retry.Policy{
		MaxRetries:              3,
		InitialInterval:         5 * time.Millisecond,
		MaxInterval:             20 * time.Millisecond,
		MaxConsecTargetFailures: 3,
	})

	// 1. UNKNOWN_TARGET_MODIFIED on non-idempotent op -> HARD REFUSED (0 executions!)
	calls := 0
	_, err := g.Execute(context.Background(), retry.OperationSpec{
		TargetKey:       "write:invoice.json",
		Idempotent:      false,
		PriorResolution: continuity.ResolutionTargetModified,
	}, func(attempt int) (bool, error) {
		calls++
		return false, nil
	})
	if !errors.Is(err, retry.ErrUnsafeTargetModified) || calls != 0 {
		t.Fatalf("UNKNOWN_TARGET_MODIFIED must never execute retry: err=%v calls=%d", err, calls)
	}

	// 2. Non-idempotent op that fails AFTER dispatch (confirmedUnrun=false, external outcome unknown) -> stops after attempt 1 without blind retry!
	calls2 := 0
	n2, err := g.Execute(context.Background(), retry.OperationSpec{
		TargetKey:  "post:webhook",
		Idempotent: false,
	}, func(attempt int) (bool, error) {
		calls2++
		return false, errors.New("socket timeout after write")
	})
	if !errors.Is(err, retry.ErrOutcomeUnverified) || n2 != 1 || calls2 != 1 {
		t.Fatalf("expected non-idempotent unknown-outcome error to stop at 1 attempt: n=%d calls=%d err=%v", n2, calls2, err)
	}

	// 3. Non-idempotent op reconciled as UNKNOWN_TARGET_UNCHANGED (proven pre-mutation crash) -> safe to execute!
	calls3 := 0
	n3, err := g.Execute(context.Background(), retry.OperationSpec{
		TargetKey:       "write:clean.json",
		Idempotent:      false,
		PriorResolution: continuity.ResolutionTargetUnchanged,
	}, func(attempt int) (bool, error) {
		calls3++
		if attempt == 1 {
			// Pre-dispatch connection error (confirmedUnrun=true) -> safe to retry once!
			return true, errors.New("dial refused before request")
		}
		return false, nil
	})
	if err != nil || n3 != 2 || calls3 != 2 {
		t.Fatalf("expected safe retry on confirmedUnrun/TargetUnchanged to succeed on attempt 2: n=%d err=%v", n3, err)
	}

	// 4. Per-target tripwire trips after 3 consecutive failures on bad target WITHOUT blocking a healthy unrelated target!
	_, err = g.Execute(context.Background(), retry.OperationSpec{
		TargetKey:  "flaky:endpoint-a",
		Idempotent: true,
	}, func(attempt int) (bool, error) {
		return true, errors.New("503 unavailable")
	})
	if !errors.Is(err, retry.ErrTargetTripwireOpen) {
		t.Fatalf("expected per-target tripwire open on endpoint-a, got %v", err)
	}
	// Unrelated target B in the same long task MUST still run normally!
	nHealthy, err := g.Execute(context.Background(), retry.OperationSpec{
		TargetKey:  "healthy:endpoint-b",
		Idempotent: true,
	}, func(attempt int) (bool, error) {
		return false, nil
	})
	if err != nil || nHealthy != 1 {
		t.Fatalf("per-target tripwire on A must NOT block healthy target B: n=%d err=%v", nHealthy, err)
	}
}
