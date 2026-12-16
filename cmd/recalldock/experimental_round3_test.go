package main

import (
	"encoding/json"
	"testing"

	"recalldock.local/recalldock/internal/store"
)

func TestRound3ReadOnlyCommandsEmitProjectScopedJSON(t *testing.T) {
	cfg := testConfig(t)
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"round3-a", "round3-b"} {
		if err := s.CreateSession(project+"-session", project, t.TempDir()); err != nil {
			s.Close()
			t.Fatal(err)
		}
	}
	add := func(project, title, content string) {
		t.Helper()
		if _, err := s.AddObservation(store.AddObservationParams{SessionID: project + "-session", Type: "experience", Title: title, Content: content, Project: project}); err != nil {
			t.Fatal(err)
		}
	}
	add("round3-a", "solar storage design", "solar panel battery storage system design for a small home")
	add("round3-a", "home battery storage", "solar panel battery storage system design for a small home backup")
	add("round3-b", "other project memory", "solar panel battery storage system design for another project")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	withArgs(t, "recalldock", "timeline", "--project", "round3-a", "--json")
	stdout, stderr := captureOutput(t, func() { cmdTimeline(cfg) })
	if stderr != "" {
		t.Fatalf("timeline stderr = %q", stderr)
	}
	var timeline struct {
		Project string `json:"project"`
		Count   int    `json:"count"`
		Entries []struct {
			Project string `json:"project"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(stdout), &timeline); err != nil {
		t.Fatalf("decode timeline JSON: %v: %s", err, stdout)
	}
	if timeline.Project != "round3-a" || timeline.Count != 2 || len(timeline.Entries) != 2 || timeline.Entries[0].Project != "round3-a" || timeline.Entries[1].Project != "round3-a" {
		t.Fatalf("timeline leaked project data or omitted rows: %+v", timeline)
	}

	withArgs(t, "recalldock", "memory", "merge-suggestions", "--project", "round3-a", "--json")
	stdout, stderr = captureOutput(t, func() { cmdMemory(cfg) })
	if stderr != "" {
		t.Fatalf("merge suggestions stderr = %q", stderr)
	}
	var suggestions struct {
		Project      string `json:"project"`
		MutatesStore bool   `json:"mutates_store"`
		Suggestions  []struct {
			SuggestedTarget int64   `json:"suggested_target"`
			SourceIDs       []int64 `json:"source_ids"`
		} `json:"suggestions"`
	}
	if err := json.Unmarshal([]byte(stdout), &suggestions); err != nil {
		t.Fatalf("decode merge suggestions JSON: %v: %s", err, stdout)
	}
	if suggestions.Project != "round3-a" || suggestions.MutatesStore || len(suggestions.Suggestions) == 0 || suggestions.Suggestions[0].SuggestedTarget == 0 || len(suggestions.Suggestions[0].SourceIDs) == 0 {
		t.Fatalf("unexpected read-only merge suggestions: %+v", suggestions)
	}

	withArgs(t, "recalldock", "projects", "health", "--project", "round3-a", "--json")
	stdout, stderr = captureOutput(t, func() { cmdProjects(cfg) })
	if stderr != "" {
		t.Fatalf("project health stderr = %q", stderr)
	}
	var health struct {
		Project string `json:"project"`
		Stats   struct {
			TotalObservations int `json:"total_observations"`
		} `json:"stats"`
	}
	if err := json.Unmarshal([]byte(stdout), &health); err != nil {
		t.Fatalf("decode project health JSON: %v: %s", err, stdout)
	}
	if health.Project != "round3-a" || health.Stats.TotalObservations != 2 {
		t.Fatalf("health report leaked or omitted project data: %+v", health)
	}
}
