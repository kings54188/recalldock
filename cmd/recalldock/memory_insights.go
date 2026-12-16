package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"recalldock.local/recalldock/internal/store"
)

type scoredMemory struct {
	Observation store.Observation `json:"observation"`
	Score       float64           `json:"score"`
	AgeDays     int               `json:"age_days"`
}

// memoryImportanceScore is a bounded ordering hint. Recall frequency raises
// importance logarithmically; age lowers it with a 90-day half-life. A pin is
// a strong but still bounded signal. It never changes memory state.
func memoryImportanceScore(o store.Observation, now time.Time) scoredMemory {
	created, _ := time.ParseInLocation("2006-01-02 15:04:05", o.CreatedAt, time.UTC)
	activity := created
	if o.LastRecallAt != nil {
		if recalled, err := time.ParseInLocation("2006-01-02 15:04:05", *o.LastRecallAt, time.UTC); err == nil {
			activity = recalled
		}
	}
	ageDays := int(math.Max(0, now.UTC().Sub(activity).Hours()/24))
	freshness := math.Exp(-math.Ln2 * float64(ageDays) / 90)
	frequency := math.Log1p(float64(max(0, o.RecallCount))) / math.Log(11)
	score := 100 * (0.65*freshness + 0.35*math.Min(1, frequency))
	if o.Pinned {
		score = math.Max(score, 90)
	}
	return scoredMemory{Observation: o, Score: math.Round(score*100) / 100, AgeDays: ageDays}
}

func cmdMemoryScore(cfg store.Config) {
	options, err := parseCLIOptions(os.Args[3:], []string{"--project", "--limit"}, []string{"--json"})
	if err != nil {
		fatal(err)
		return
	}
	project := strings.TrimSpace(options.Values["--project"])
	if project == "" {
		fatal(errors.New("memory score requires --project PROJECT"))
		return
	}
	limit, err := options.integer("--limit", 20, 1, 100)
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
	observations, err := s.RecentObservations(project, "", 1000)
	if err != nil {
		fatal(err)
		return
	}
	now := time.Now().UTC()
	items := make([]scoredMemory, 0, len(observations))
	for _, observation := range observations {
		items = append(items, memoryImportanceScore(observation, now))
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Score != items[j].Score {
			return items[i].Score > items[j].Score
		}
		return items[i].Observation.ID > items[j].Observation.ID
	})
	if len(items) > limit {
		items = items[:limit]
	}
	if options.Flags["--json"] {
		if err := writeCLIJSON(map[string]any{"project": project, "formula": "0.65*90-day freshness + 0.35*log1p(recall_count), pinned floor 90; score 0..100", "memories": items}); err != nil {
			fatal(err)
		}
		return
	}
	for _, item := range items {
		fmt.Printf("%.2f  age=%dd recalls=%d #%d %s\n", item.Score, item.AgeDays, item.Observation.RecallCount, item.Observation.ID, item.Observation.Title)
	}
}

func parseBriefDate(value string, end bool) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{"2006-01-02", time.RFC3339, "2006-01-02 15:04:05"} {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			if layout == "2006-01-02" && end {
				parsed = parsed.Add(24 * time.Hour)
			}
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid date %q: use YYYY-MM-DD or RFC3339", value)
}

func cmdBrief(cfg store.Config) {
	options, err := parseCLIOptions(os.Args[2:], []string{"--project", "--since", "--until", "--limit", "--output"}, nil)
	if err != nil {
		fatal(err)
		return
	}
	project := strings.TrimSpace(options.Values["--project"])
	if project == "" {
		fatal(errors.New("brief requires --project PROJECT"))
		return
	}
	since, err := parseBriefDate(options.Values["--since"], false)
	if err != nil {
		fatal(err)
		return
	}
	until, err := parseBriefDate(options.Values["--until"], true)
	if err != nil {
		fatal(err)
		return
	}
	if !since.IsZero() && !until.IsZero() && !since.Before(until) {
		fatal(errors.New("--since must be before --until"))
		return
	}
	limit, err := options.integer("--limit", 500, 1, 2000)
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
	sinceText, untilText := "", ""
	if !since.IsZero() {
		sinceText = since.Format("2006-01-02 15:04:05")
	}
	if !until.IsZero() {
		untilText = until.Format("2006-01-02 15:04:05")
	}
	observations, err := s.ObservationsCreatedBetween(project, sinceText, untilText, limit)
	if err != nil {
		fatal(err)
		return
	}
	selected := make([]scoredMemory, 0, len(observations))
	for _, o := range observations {
		selected = append(selected, memoryImportanceScore(o, time.Now().UTC()))
	}
	sort.SliceStable(selected, func(i, j int) bool {
		if selected[i].Score != selected[j].Score {
			return selected[i].Score > selected[j].Score
		}
		return selected[i].Observation.ID > selected[j].Observation.ID
	})
	var out strings.Builder
	fmt.Fprintf(&out, "# RecallDock 项目简报：%s\n\n", project)
	fmt.Fprintf(&out, "- 时间范围：%s 至 %s\n- 记忆数：%d\n\n", briefDateLabel(since, "不限"), briefDateLabel(until, "不限"), len(selected))
	out.WriteString("## 重点记忆\n\n")
	if len(selected) == 0 {
		out.WriteString("此时间范围内没有记忆。\n")
	} else {
		for i, item := range selected {
			if i == 8 {
				break
			}
			o := item.Observation
			body := strings.TrimSpace(o.EffectiveAbstract())
			if body == "" {
				body = strings.TrimSpace(o.Content)
			}
			body = briefExcerpt(body, 400)
			fmt.Fprintf(&out, "### %s\n\n- 日期：%s · 重要性：%.2f · 召回：%d 次\n\n%s\n\n", markdownText(o.Title), o.CreatedAt, item.Score, o.RecallCount, markdownText(body))
		}
	}
	selectedIDs := make(map[int64]bool, len(selected))
	for _, item := range selected {
		selectedIDs[item.Observation.ID] = true
	}
	groups, err := s.SimilarMemoryGroups(project, 0.7, 10)
	if err == nil && len(groups) > 0 {
		out.WriteString("## 相似记忆建议\n\n")
		for _, group := range groups {
			inRange := true
			for _, o := range group.Observations {
				if !selectedIDs[o.ID] {
					inRange = false
					break
				}
			}
			if !inRange {
				continue
			}
			fmt.Fprintf(&out, "- 相似度 %.2f，建议以 #%d 为主：", group.Score, group.SuggestedTarget)
			for i, o := range group.Observations {
				if i > 0 {
					out.WriteString(", ")
				}
				fmt.Fprintf(&out, "#%d %s", o.ID, markdownText(o.Title))
			}
			out.WriteString("\n")
		}
	}
	output := options.Values["--output"]
	if output == "" {
		fmt.Print(out.String())
		return
	}
	if err := os.WriteFile(output, []byte(out.String()), 0600); err != nil {
		fatal(err)
		return
	}
	fmt.Printf("Brief exported to %s (%d memories)\n", output, len(selected))
}

func briefDateLabel(t time.Time, empty string) string {
	if t.IsZero() {
		return empty
	}
	return t.Format(time.RFC3339)
}
func briefExcerpt(s string, max int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > max {
		return string(r[:max]) + "…"
	}
	return string(r)
}
func markdownText(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(s), "\r", ""), "\n", " ")
	for _, marker := range []string{"\\", "`", "*", "_", "[", "]", "<", ">", "|"} {
		s = strings.ReplaceAll(s, marker, "\\"+marker)
	}
	return s
}
