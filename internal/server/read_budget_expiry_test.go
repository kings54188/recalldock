package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHTTPAutoReadBudgetRotatesAfterExpiry(t *testing.T) {
	st := newServerTestStore(t)
	if err := st.CreateSession("exp", "budget-exp", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	srv := New(st, 0)
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stats?project=budget-exp", nil))
	if rec.Code != 200 {
		t.Fatalf("first stats: %d %s", rec.Code, rec.Body.String())
	}
	srv.readMu.Lock()
	old, ok := srv.readBudgets["budget-exp"]
	srv.readMu.Unlock()
	if !ok || old.ID == "" {
		t.Fatalf("expected auto-created budget, got %+v ok=%v", old, ok)
	}

	const past = "2000-01-01 00:00:00"
	srv.readMu.Lock()
	old.ExpiresAt = past
	srv.readBudgets["budget-exp"] = old
	srv.readMu.Unlock()
	if _, err := st.DB().Exec(`UPDATE read_budgets SET expires_at=? WHERE id=?`, past, old.ID); err != nil {
		t.Fatal(err)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stats?project=budget-exp", nil))
	if rec.Code != 200 {
		t.Fatalf("stats after 24h expiry: %d %s", rec.Code, rec.Body.String())
	}
	srv.readMu.Lock()
	rotated := srv.readBudgets["budget-exp"]
	srv.readMu.Unlock()
	if rotated.ID == old.ID || rotated.ID == "" {
		t.Fatalf("expired budget was not rotated: old=%q new=%q", old.ID, rotated.ID)
	}
	if rotated.Expired(time.Now().UTC()) {
		t.Fatalf("rotated budget is already expired: %+v", rotated)
	}
}
