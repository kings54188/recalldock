package store

import (
	"fmt"
	"testing"
)

func TestSimilarMemoryGroupsEqualScoresHaveStableOrderBeforeLimit(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	const project = "similar-order"
	if err := s.CreateSession("similar-order-session", project, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	var newest []int64
	for group := 0; group < 8; group++ {
		words := []string{fmt.Sprintf("lexicon%02d", group), fmt.Sprintf("cedar%02d", group), fmt.Sprintf("orbit%02d", group), fmt.Sprintf("meadow%02d", group)}
		for member := 0; member < 2; member++ {
			title, content := words[0]+" "+words[1]+" "+words[2], words[3]
			if member == 1 {
				title = words[2] + " " + words[1] + " " + words[0]
			}
			id, err := s.AddObservation(AddObservationParams{SessionID: "similar-order-session", Project: project, Type: "experience", Title: title, Content: content})
			if err != nil {
				t.Fatal(err)
			}
			if member == 1 {
				newest = append(newest, id)
			}
		}
	}
	for attempt := 0; attempt < 24; attempt++ {
		for _, limit := range []int{8, 3, 1} {
			groups, err := s.SimilarMemoryGroups(project, 0.95, limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(groups) != limit {
				t.Fatalf("groups=%d, want %d", len(groups), limit)
			}
			for i, group := range groups {
				want := newest[len(newest)-1-i]
				if group.Score != 1 || len(group.Observations) != 2 {
					t.Fatalf("unexpected equal-score fixture: %+v", group)
				}
				if group.Observations[0].ID != want {
					t.Fatalf("attempt=%d limit=%d group=%d newest ID=%d, want %d; equal-score groups must keep newest ID order before limiting", attempt, limit, i, group.Observations[0].ID, want)
				}
			}
		}
	}
}
