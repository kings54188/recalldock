package mcp

import (
	"testing"
	"time"
)

func TestMCPAutoReadBudgetRotatesAfterExpiry(t *testing.T) {
	s := newMCPTestStore(t)

	gate := newMCPReadGate(s, MCPConfig{DefaultProject: "budget-exp"})
	if gate.err != nil || gate.state.ID == "" {
		t.Fatalf("newMCPReadGate: state=%+v err=%v", gate.state, gate.err)
	}
	old := gate.state
	const past = "2000-01-01 00:00:00"
	gate.mu.Lock()
	gate.state.ExpiresAt = past
	gate.mu.Unlock()
	if _, err := s.DB().Exec(`UPDATE read_budgets SET expires_at=? WHERE id=?`, past, old.ID); err != nil {
		t.Fatal(err)
	}
	next, err := gate.budgetFor("budget-exp")
	if err != nil {
		t.Fatalf("budgetFor after expiry: %v", err)
	}
	if next.ID == old.ID || next.Expired(time.Now().UTC()) {
		t.Fatalf("expired default-project budget was not rotated: old=%q next=%+v", old.ID, next)
	}

	// Per-project cache path (no DefaultProject).
	cacheGate := newMCPReadGate(s, MCPConfig{})
	first, err := cacheGate.budgetFor("other-proj")
	if err != nil || first.ID == "" {
		t.Fatalf("first budgetFor: state=%+v err=%v", first, err)
	}
	cacheGate.mu.Lock()
	expired := cacheGate.budgets["other-proj"]
	expired.ExpiresAt = past
	cacheGate.budgets["other-proj"] = expired
	cacheGate.mu.Unlock()
	if _, err := s.DB().Exec(`UPDATE read_budgets SET expires_at=? WHERE id=?`, past, first.ID); err != nil {
		t.Fatal(err)
	}
	second, err := cacheGate.budgetFor("other-proj")
	if err != nil {
		t.Fatalf("cached budgetFor after expiry: %v", err)
	}
	if second.ID == first.ID || second.Expired(time.Now().UTC()) {
		t.Fatalf("expired cached budget was not rotated: old=%q next=%+v", first.ID, second)
	}
}
