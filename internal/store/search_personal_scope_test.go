package store

import (
	"testing"
)

func TestSearchPersonalScopeCrossProjectVisibility(t *testing.T) {
	s := newTestStore(t)

	for _, proj := range []string{"proj-a", "proj-b"} {
		if err := s.CreateSession("sess-"+proj, proj, "/tmp/"+proj); err != nil {
			t.Fatalf("create session %s: %v", proj, err)
		}
	}

	// Seed 4 observations across proj-a and proj-b with both ASCII and CJK tokens.
	idAProj, err := s.AddObservation(AddObservationParams{
		SessionID: "sess-proj-a",
		Project:   "proj-a",
		Scope:     "project",
		Type:      "decision",
		Title:     "AlphaGuard 项目规则",
		Content:   "AlphaGuard 仅属于 proj-a 的项目级约束安全防线",
	})
	if err != nil {
		t.Fatalf("add proj-a project: %v", err)
	}
	idAPers, err := s.AddObservation(AddObservationParams{
		SessionID: "sess-proj-a",
		Project:   "proj-a",
		Scope:     "personal",
		Type:      "lesson",
		Title:     "AlphaGuard 个人通用 A",
		Content:   "AlphaGuard 个人通用安全防线 A",
	})
	if err != nil {
		t.Fatalf("add proj-a personal: %v", err)
	}
	idBProj, err := s.AddObservation(AddObservationParams{
		SessionID: "sess-proj-b",
		Project:   "proj-b",
		Scope:     "project",
		Type:      "decision",
		Title:     "AlphaGuard 项目 B 私有",
		Content:   "AlphaGuard 仅属于 proj-b 的私有安全防线",
	})
	if err != nil {
		t.Fatalf("add proj-b project: %v", err)
	}
	idBPers, err := s.AddObservation(AddObservationParams{
		SessionID: "sess-proj-b",
		Project:   "proj-b",
		Scope:     "personal",
		Type:      "lesson",
		Title:     "AlphaGuard 跨项目个人红线 B",
		Content:   "AlphaGuard 来自 proj-b 但为 personal 跨项目安全防线",
	})
	if err != nil {
		t.Fatalf("add proj-b personal: %v", err)
	}

	hasIDs := func(results []SearchResult) map[int64]bool {
		m := make(map[int64]bool, len(results))
		for _, r := range results {
			m[r.ID] = true
		}
		return m
	}

	queries := []string{"AlphaGuard", "安全防线"}
	for _, q := range queries {
		// 1. Default project search (Project="proj-a", Scope=""):
		//    must return proj-a (project + personal) AND proj-b (personal), excluding proj-b (project).
		resp, err := s.SearchDetailed(q, SearchOptions{Project: "proj-a", Limit: 10})
		if err != nil {
			t.Fatalf("SearchDetailed(%q, default): %v", q, err)
		}
		got := hasIDs(resp.Results)
		if !got[idAProj] || !got[idAPers] || !got[idBPers] || got[idBProj] {
			t.Fatalf("default search(%q) in proj-a got=%v; want {%d,%d,%d} and NOT %d", q, got, idAProj, idAPers, idBPers, idBProj)
		}

		// Also verify SearchPreview (read-only projection / CJK preview path).
		prev, err := s.SearchPreview(q, SearchOptions{Project: "proj-a", Limit: 10})
		if err != nil {
			t.Fatalf("SearchPreview(%q, default): %v", q, err)
		}
		gotPrev := hasIDs(prev)
		if !gotPrev[idAProj] || !gotPrev[idAPers] || !gotPrev[idBPers] || gotPrev[idBProj] {
			t.Fatalf("preview search(%q) in proj-a got=%v; want {%d,%d,%d} and NOT %d", q, gotPrev, idAProj, idAPers, idBPers, idBProj)
		}

		// 2. Explicit Scope="project" in proj-a: strictly proj-a project only.
		respProj, err := s.SearchDetailed(q, SearchOptions{Project: "proj-a", Scope: "project", Limit: 10})
		if err != nil {
			t.Fatalf("SearchDetailed(%q, scope=project): %v", q, err)
		}
		gotProj := hasIDs(respProj.Results)
		if !gotProj[idAProj] || gotProj[idAPers] || gotProj[idBPers] || gotProj[idBProj] {
			t.Fatalf("scope=project search(%q) in proj-a got=%v; want only %d", q, gotProj, idAProj)
		}

		// 3. Explicit Scope="personal" in proj-a: cross-project personal only (both proj-a and proj-b personal).
		respPers, err := s.SearchDetailed(q, SearchOptions{Project: "proj-a", Scope: "personal", Limit: 10})
		if err != nil {
			t.Fatalf("SearchDetailed(%q, scope=personal): %v", q, err)
		}
		gotPers := hasIDs(respPers.Results)
		if !gotPers[idAPers] || !gotPers[idBPers] || gotPers[idAProj] || gotPers[idBProj] {
			t.Fatalf("scope=personal search(%q) in proj-a got=%v; want only {%d,%d}", q, gotPers, idAPers, idBPers)
		}
	}
}
