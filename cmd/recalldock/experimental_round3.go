package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"recalldock.local/recalldock/internal/store"
)

// cmdMemoryMergeSuggestions is an explicit, read-only alias for the existing
// similarity scanner with wording that matches the operator task.
func cmdMemoryMergeSuggestions(cfg store.Config) {
	options, err := parseCLIOptions(os.Args[3:], []string{"--project", "--threshold", "--limit"}, []string{"--json"})
	if err != nil {
		fatal(err)
		return
	}
	project := strings.TrimSpace(options.Values["--project"])
	if project == "" {
		fatal(errors.New("memory merge-suggestions requires --project PROJECT"))
		return
	}
	threshold := 0.7
	if value := options.Values["--threshold"]; value != "" {
		threshold, err = strconv.ParseFloat(value, 64)
		if err != nil || threshold <= 0 || threshold >= 1 {
			fatal(errors.New("--threshold must be between 0 and 1"))
			return
		}
	}
	limit, err := options.integer("--limit", 20, 1, 50)
	if err != nil {
		fatal(err)
		return
	}
	cfg.ReadOnly = true
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()
	project, err = s.ResolveExistingProject(project)
	if err != nil {
		fatal(err)
		return
	}
	groups, err := s.SimilarMemoryGroups(project, threshold, limit)
	if err != nil {
		fatal(err)
		return
	}
	if options.Flags["--json"] {
		type suggestion struct {
			Score           float64  `json:"score"`
			SuggestedTarget int64    `json:"suggested_target"`
			SourceIDs       []int64  `json:"source_ids"`
			Titles          []string `json:"titles"`
			Reason          string   `json:"reason"`
		}
		out := make([]suggestion, 0, len(groups))
		for _, group := range groups {
			item := suggestion{Score: group.Score, SuggestedTarget: group.SuggestedTarget, Reason: "high lexical overlap; review the target and archive sources only after refining it"}
			for _, observation := range group.Observations {
				if observation.ID != group.SuggestedTarget {
					item.SourceIDs = append(item.SourceIDs, observation.ID)
					item.Titles = append(item.Titles, observation.Title)
				}
			}
			out = append(out, item)
		}
		if err := writeCLIJSON(map[string]any{"project": project, "threshold": threshold, "suggestions": out, "mutates_store": false}); err != nil {
			fatal(err)
		}
		return
	}
	if len(groups) == 0 {
		fmt.Printf("No merge suggestions above threshold %.2f in %s\n", threshold, project)
		return
	}
	for index, group := range groups {
		fmt.Printf("Suggestion %d score=%.2f target=#%d\n", index+1, group.Score, group.SuggestedTarget)
		for _, observation := range group.Observations {
			marker := "source"
			if observation.ID == group.SuggestedTarget {
				marker = "target"
			}
			fmt.Printf("  %-6s #%d %s\n", marker, observation.ID, observation.Title)
		}
	}
	fmt.Println("Review and refine the target, then run memory consolidate explicitly.")
}

func cmdProjectHealth(cfg store.Config) {
	options, err := parseCLIOptions(os.Args[3:], []string{"--project"}, []string{"--json"})
	if err != nil {
		fatal(err)
		return
	}
	project := strings.TrimSpace(options.Values["--project"])
	if project == "" {
		fatal(errors.New("projects health requires --project PROJECT"))
		return
	}
	cfg.ReadOnly = true
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()
	project, err = s.ResolveExistingProject(project)
	if err != nil {
		fatal(err)
		return
	}
	report, err := s.BuildProjectHealthReport(project, time.Now().UTC())
	if err != nil {
		fatal(err)
		return
	}
	if options.Flags["--json"] {
		if err := writeCLIJSON(report); err != nil {
			fatal(err)
		}
		return
	}
	fmt.Printf("Project health: %s\nScore: %d/100 (%s)\n", report.Project, report.Score, report.Status)
	fmt.Printf("Memories: %d · sessions: %d · prompts: %d\n", report.Stats.TotalObservations, report.Stats.TotalSessions, report.Stats.TotalPrompts)
	fmt.Printf("Overdue reviews: %d · orphan relations: %d · conflicts: %d · duplicate groups: %d\n", report.MemoryHealth.OverdueReviews, report.MemoryHealth.OrphanRelations, report.MemoryHealth.ConflictRelations, report.DuplicateGroups)
	for _, recommendation := range report.Recommendations {
		fmt.Printf("- %s\n", recommendation)
	}
}
