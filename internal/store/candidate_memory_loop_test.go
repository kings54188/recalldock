package store

import (
	"strings"
	"testing"
	"time"
)

func TestTieredVerifiedOutcomeAutoAdmitsWhileDecisionStaysPending(t *testing.T) {
	s := newCandidateTestStore(t)
	id, err := s.AddObservation(AddObservationParams{
		SessionID: "candidate-session", Project: "candidate-project",
		Type: "decision", Title: "Baseline", Content: "Baseline source observation",
	})
	if err != nil {
		t.Fatal(err)
	}
	source, err := s.GetObservation(id)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := s.SelectObservationForEdit(id)
	if err != nil {
		t.Fatal(err)
	}
	validObsRef := CandidateEvidenceRef{Kind: EvidenceKindObservation, Ref: source.SyncID, Digest: snap.SnapshotSHA256}

	// Checked mode must still refuse non-snapshot test/command refs for verified_outcome.
	if err := s.SetCandidateAdmissionMode("checked"); err != nil {
		t.Fatal(err)
	}
	checkedRes, err := s.CommitMemoryCandidates(CommitMemoryCandidatesParams{
		SessionID: "candidate-session", Project: "candidate-project",
		Candidates: []MemoryCandidateInput{{
			Category: CandidateCategoryVerifiedOutcome, Statement: "Checked mode requires local observation or file snapshot",
			Confidence: 0.95, EvidenceRefs: []CandidateEvidenceRef{{Kind: EvidenceKindCommand, Ref: "go vet ./... exit 0"}},
		}},
	})
	if err != nil || checkedRes.Promoted != 0 || checkedRes.Review != 1 {
		t.Fatalf("checked mode promoted non-snapshot ref: %+v %v", checkedRes, err)
	}

	// Stage one verified_outcome and one decision while in manual mode so
	// we can verify tiered sweep promotes verified_outcome while skipping decision.
	if err := s.SetCandidateAdmissionMode("manual"); err != nil {
		t.Fatal(err)
	}
	pre, err := s.CommitMemoryCandidates(CommitMemoryCandidatesParams{
		SessionID: "candidate-session", Project: "candidate-project",
		Candidates: []MemoryCandidateInput{
			{
				Category: CandidateCategoryVerifiedOutcome, Statement: "Prior verified outcome waiting for sweep",
				Confidence: 0.9, EvidenceRefs: []CandidateEvidenceRef{{Kind: EvidenceKindTest, Ref: "go test ./internal/store PASS"}},
			},
			{
				Category: CandidateCategoryDecision, Statement: "Prior decision must stay pending across sweep",
				Confidence: 0.95, EvidenceRefs: []CandidateEvidenceRef{validObsRef},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if pre.Promoted != 0 || pre.Review != 2 {
		t.Fatalf("manual mode unexpectedly promoted: %+v", pre)
	}

	// Switch to tiered-v4 and verify explicit sweep promotes verified_outcome only.
	if err := s.SetCandidateAdmissionMode("tiered"); err != nil {
		t.Fatal(err)
	}
	swept, err := s.AdmitPendingMemoryCandidates()
	if err != nil {
		t.Fatal(err)
	}
	if swept.Scanned != 3 || swept.Promoted != 2 || swept.Remaining != 1 || swept.Skipped != 1 {
		t.Fatalf("sweep should promote only verified_outcome entries, got %+v", swept)
	}
	decCand, err := s.GetMemoryCandidate(pre.CandidateIDs[1])
	if err != nil || decCand.Status != CandidateStatusReview {
		t.Fatalf("decision candidate was not kept pending: %+v %v", decCand, err)
	}

	commit := func(input MemoryCandidateInput) *CommitMemoryCandidatesResult {
		t.Helper()
		r, err := s.CommitMemoryCandidates(CommitMemoryCandidatesParams{
			SessionID: "candidate-session", Project: "candidate-project",
			Candidates: []MemoryCandidateInput{input},
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	// verified_outcome with test/command/source ref auto-promotes on zero-observation evidence.
	for _, ref := range []CandidateEvidenceRef{
		{Kind: EvidenceKindTest, Ref: "go test ./internal/store => ok"},
		{Kind: EvidenceKindCommand, Ref: "go vet ./... => exit 0"},
		{Kind: EvidenceKindSource, Ref: "work-checkpoint:main@g2/verify-loop"},
	} {
		r := commit(MemoryCandidateInput{
			Category:     CandidateCategoryVerifiedOutcome,
			Statement:    "Auto promoted verified outcome via " + ref.Kind,
			Confidence:   0.9,
			EvidenceRefs: []CandidateEvidenceRef{ref},
		})
		if r.Promoted != 1 || r.Review != 0 {
			t.Fatalf("verified_outcome (%s) did not auto-promote: %+v", ref.Kind, r)
		}
		c, err := s.GetMemoryCandidate(r.CandidateIDs[0])
		if err != nil || c.Status != CandidateStatusPromoted || c.PromotedObservationSyncID == "" {
			t.Fatalf("promoted candidate missing observation link: %+v %v", c, err)
		}
	}

	// Guards that must remain enforced for verified_outcome under tiered:
	if r := commit(MemoryCandidateInput{Category: CandidateCategoryVerifiedOutcome, Statement: "No evidence verified outcome", Confidence: 0.95}); r.Promoted != 0 || r.Review != 1 {
		t.Fatalf("evidence-free verified_outcome promoted: %+v", r)
	}
	if r := commit(MemoryCandidateInput{Category: CandidateCategoryVerifiedOutcome, Statement: "Below confidence threshold outcome", Confidence: 0.84, EvidenceRefs: []CandidateEvidenceRef{{Kind: EvidenceKindTest, Ref: "ok"}}}); r.Promoted != 0 || r.Review != 1 {
		t.Fatalf("low confidence verified_outcome promoted: %+v", r)
	}
	if r := commit(MemoryCandidateInput{Category: CandidateCategoryVerifiedOutcome, Statement: "Topic key verified outcome", Confidence: 0.95, ProposedTopicKey: "loop/outcome", EvidenceRefs: []CandidateEvidenceRef{{Kind: EvidenceKindTest, Ref: "ok"}}}); r.Promoted != 0 || r.Review != 1 {
		t.Fatalf("topic-key verified_outcome promoted: %+v", r)
	}
	if r := commit(MemoryCandidateInput{
		Category: CandidateCategoryVerifiedOutcome, Statement: "Mixed bad observation digest must still reject",
		Confidence: 0.95,
		EvidenceRefs: []CandidateEvidenceRef{
			{Kind: EvidenceKindTest, Ref: "go test PASS"},
			{Kind: EvidenceKindObservation, Ref: source.SyncID, Digest: strings.Repeat("0", 64)},
		},
	}); r.Promoted != 0 || r.Review != 1 || r.Results[0].Reason != "evidence_not_verified" {
		t.Fatalf("bad observation ref bypassed verification: %+v", r)
	}
	if r := commit(MemoryCandidateInput{Category: CandidateCategoryDecision, Statement: "High confidence decision must stay pending", Confidence: 0.99, EvidenceRefs: []CandidateEvidenceRef{validObsRef}}); r.Promoted != 0 || r.Review != 1 {
		t.Fatalf("decision auto-promoted in tiered mode: %+v", r)
	}
}

func TestPendingCandidateSummaryAndExpiredStats(t *testing.T) {
	s := newCandidateTestStore(t)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	commitAt := func(at time.Time, ttl time.Duration, category, stmt string) string {
		t.Helper()
		r, err := s.CommitMemoryCandidates(CommitMemoryCandidatesParams{
			SessionID: "candidate-session", Project: "candidate-project",
			Policy:     CandidateAdmissionPolicy{Now: at, TTL: ttl},
			Candidates: []MemoryCandidateInput{{Category: category, Statement: stmt, Confidence: 0.9}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return r.CandidateIDs[0]
	}

	expiredID := commitAt(now.Add(-48*time.Hour), time.Hour, CandidateCategoryDecision, "Decision already transitioned to expired")
	if n, err := s.ExpireMemoryCandidates(now.Add(-24 * time.Hour)); err != nil || n != 1 {
		t.Fatalf("ExpireMemoryCandidates: n=%d err=%v", n, err)
	}
	overdueID := commitAt(now.Add(-10*time.Hour), time.Hour, CandidateCategoryDecision, "Overdue decision waiting for operator review")
	freshID := commitAt(now, 48*time.Hour, CandidateCategoryDecision, "Fresh decision with future expiry")
	_ = commitAt(now, 12*time.Hour, CandidateCategoryProcedure, "Procedure due within 24h")

	stats, err := s.CandidateReviewStats("candidate-project", now)
	if err != nil {
		t.Fatal(err)
	}
	if stats.PendingTotal != 3 || stats.OverdueTotal != 1 || stats.DueWithin24h != 1 || stats.ExpiredTotal != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	summary, err := s.PendingCandidateSummary("candidate-project", CandidateCategoryDecision, 50, now)
	if err != nil {
		t.Fatal(err)
	}
	if summary.PendingTotal != 2 || summary.OverdueTotal != 1 || summary.ExpiredTotal != 1 || len(summary.Items) != 2 {
		t.Fatalf("unexpected decision summary: %+v", summary)
	}
	if summary.Items[0].ID != overdueID || !summary.Items[0].Overdue || summary.Items[1].ID != freshID || summary.Items[1].Overdue {
		t.Fatalf("items not ordered by earliest expiry / overdue flag wrong: %+v", summary.Items)
	}
	if summary.Items[0].ID == expiredID {
		t.Fatalf("already-expired row appeared in pending list: %+v", summary.Items)
	}
	if summary.Items[0].Title == "" || summary.Items[0].Preview == "" || summary.Items[0].ExpiresAt == "" || summary.Items[0].SnapshotSHA256 == "" {
		t.Fatalf("pending summary item missing required fields: %+v", summary.Items[0])
	}
	if _, err := s.PendingCandidateSummary("candidate-project", "not-a-category", 50, now); err == nil {
		t.Fatal("unknown category accepted")
	}
}
