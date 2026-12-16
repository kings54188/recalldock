package store

import (
	"testing"
	"time"
)

func TestProjectTimelineIsScopedChronologicalAndHalfOpen(t *testing.T) {
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, project := range []string{"timeline-a", "timeline-b"} {
		if err := s.CreateSession(project+"-session", project, t.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
	add := func(project, title string) int64 {
		id, err := s.AddObservation(AddObservationParams{SessionID: project + "-session", Type: "experience", Title: title, Content: "synthetic timeline preview", Project: project})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := add("timeline-a", "first")
	second := add("timeline-a", "second")
	add("timeline-b", "other project")
	if _, err := s.db.Exec(`UPDATE observations SET created_at=? WHERE id=?`, "2026-01-01 00:00:00", first); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE observations SET created_at=? WHERE id=?`, "2026-01-02 00:00:00", second); err != nil {
		t.Fatal(err)
	}
	got, err := s.ProjectTimeline("timeline-a", "2026-01-01 00:00:00", "2026-01-02 00:00:00", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != first {
		t.Fatalf("timeline = %+v, want first item only", got)
	}
	if len(got[0].Preview) > 240 {
		t.Fatalf("preview length = %d", len(got[0].Preview))
	}
}

func TestProjectHealthReportUsesOnlySelectedProject(t *testing.T) {
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, project := range []string{"health-a", "health-b"} {
		if err := s.CreateSession(project+"-session", project, t.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
	add := func(project, title, content string, reviewAfter string) {
		id, err := s.AddObservation(AddObservationParams{SessionID: project + "-session", Type: "experience", Title: title, Content: content, Project: project})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE observations SET review_after=? WHERE id=?`, reviewAfter, id); err != nil {
			t.Fatal(err)
		}
	}
	add("health-a", "unique a", "alpha beta gamma delta", "2020-01-01T00:00:00Z")
	add("health-b", "duplicate b one", "solar panel battery energy storage system", "2020-01-01T00:00:00Z")
	add("health-b", "duplicate b two", "solar panel battery energy storage system design", "2020-01-01T00:00:00Z")
	report, err := s.BuildProjectHealthReport("health-a", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if report.Project != "health-a" || report.Stats.TotalObservations != 1 || report.MemoryHealth.OverdueReviews != 1 || report.DuplicateGroups != 0 {
		t.Fatalf("project report leaked or missed data: %+v", report)
	}
	if report.Score != 95 || report.Status != "healthy" {
		t.Fatalf("unexpected deterministic score/status: %d %s", report.Score, report.Status)
	}
}
