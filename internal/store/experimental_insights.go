package store

import (
	"fmt"
	"strings"
	"time"
)

// ProjectTimelineEntry is the compact read model used by the experimental
// project timeline view. It deliberately omits full bodies from the default
// projection while keeping a bounded preview for terminal output.
type ProjectTimelineEntry struct {
	ID        int64  `json:"id"`
	SessionID string `json:"session_id"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	Preview   string `json:"preview"`
	Project   string `json:"project"`
	Scope     string `json:"scope"`
	CreatedAt string `json:"created_at"`
}

// ProjectTimeline returns active observations in chronological order. The
// range is half-open: since <= created_at < until.
func (s *Store) ProjectTimeline(project, since, until string, limit int) ([]ProjectTimelineEntry, error) {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return nil, fmt.Errorf("project is required")
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 2000 {
		limit = 2000
	}
	query := `SELECT id,ifnull(session_id,''),type,title,
		 substr(replace(replace(trim(content), char(10), ' '), char(13), ' '),1,240),
		 ifnull(project,''),scope,created_at
		 FROM observations WHERE deleted_at IS NULL AND archived_at IS NULL AND lower(project)=?`
	args := []any{project}
	if strings.TrimSpace(since) != "" {
		query += " AND datetime(created_at) >= datetime(?)"
		args = append(args, since)
	}
	if strings.TrimSpace(until) != "" {
		query += " AND datetime(created_at) < datetime(?)"
		args = append(args, until)
	}
	query += " ORDER BY datetime(created_at) ASC, id ASC LIMIT ?"
	args = append(args, limit)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("project timeline query: %w", err)
	}
	defer rows.Close()
	result := make([]ProjectTimelineEntry, 0)
	for rows.Next() {
		var entry ProjectTimelineEntry
		if err := rows.Scan(&entry.ID, &entry.SessionID, &entry.Type, &entry.Title, &entry.Preview, &entry.Project, &entry.Scope, &entry.CreatedAt); err != nil {
			return nil, fmt.Errorf("project timeline scan: %w", err)
		}
		result = append(result, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("project timeline rows: %w", err)
	}
	return result, nil
}

type ProjectHealthReport struct {
	Project         string                     `json:"project"`
	GeneratedAt     string                     `json:"generated_at"`
	Score           int                        `json:"score"`
	Status          string                     `json:"status"`
	Stats           *Stats                     `json:"stats"`
	MemoryHealth    MemoryHealthSnapshot       `json:"memory_health"`
	Classification  *MemoryClassificationStats `json:"classification"`
	DuplicateGroups int                        `json:"duplicate_groups"`
	Recommendations []string                   `json:"recommendations"`
}

// BuildProjectHealthReport combines existing read-only diagnostics into a
// bounded project-level report. It does not mutate memories or relations.
func (s *Store) BuildProjectHealthReport(project string, now time.Time) (*ProjectHealthReport, error) {
	project, err := s.ResolveExistingProject(project)
	if err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	stats, err := s.StatsForProject(project)
	if err != nil {
		return nil, err
	}
	health, err := s.projectHealthSnapshot(now, project)
	if err != nil {
		return nil, err
	}
	classification, err := s.MemoryClassificationStats(project)
	if err != nil {
		return nil, err
	}
	groups, err := s.SimilarMemoryGroups(project, 0.7, 100)
	if err != nil {
		return nil, err
	}
	score := 100
	recommendations := make([]string, 0, 4)
	if health.OrphanRelations > 0 {
		score -= minInt(health.OrphanRelations*20, 40)
		recommendations = append(recommendations, "repair orphan memory relations")
	}
	if health.ConflictRelations > 0 {
		score -= minInt(health.ConflictRelations*15, 30)
		recommendations = append(recommendations, "review conflicting memory relations")
	}
	if health.OverdueReviews > 0 {
		score -= minInt(health.OverdueReviews*5, 25)
		recommendations = append(recommendations, "refresh overdue memories")
	}
	if len(groups) > 0 {
		score -= minInt(len(groups)*3, 20)
		recommendations = append(recommendations, "review duplicate merge suggestions")
	}
	if len(classification.AmbiguousTypes) > 0 {
		score -= minInt(len(classification.AmbiguousTypes)*2, 10)
		recommendations = append(recommendations, "classify legacy memory types")
	}
	if score < 0 {
		score = 0
	}
	status := "healthy"
	if score < 85 {
		status = "watch"
	}
	if score < 60 {
		status = "needs_attention"
	}
	return &ProjectHealthReport{Project: project, GeneratedAt: now.UTC().Format(time.RFC3339), Score: score, Status: status, Stats: stats, MemoryHealth: health, Classification: classification, DuplicateGroups: len(groups), Recommendations: recommendations}, nil
}

func (s *Store) projectHealthSnapshot(now time.Time, project string) (MemoryHealthSnapshot, error) {
	var out MemoryHealthSnapshot
	queries := []struct {
		query string
		args  []any
		dest  *int
	}{
		{`SELECT count(*) FROM observations WHERE deleted_at IS NULL AND archived_at IS NULL AND project=?`, []any{project}, &out.ActiveObservations},
		{`SELECT count(*) FROM memory_relations r LEFT JOIN observations a ON a.sync_id=r.source_id AND a.deleted_at IS NULL LEFT JOIN observations b ON b.sync_id=r.target_id AND b.deleted_at IS NULL WHERE (a.project=? OR b.project=?) AND (r.judgment_status=? OR a.id IS NULL OR b.id IS NULL)`, []any{project, project, JudgmentStatusOrphaned}, &out.OrphanRelations},
		{`SELECT count(*) FROM memory_relations r JOIN observations a ON a.sync_id=r.source_id AND a.deleted_at IS NULL JOIN observations b ON b.sync_id=r.target_id AND b.deleted_at IS NULL WHERE a.project=? AND b.project=? AND r.relation=? AND r.judgment_status!=?`, []any{project, project, RelationConflictsWith, JudgmentStatusOrphaned}, &out.ConflictRelations},
		{`SELECT count(*) FROM observations WHERE deleted_at IS NULL AND archived_at IS NULL AND project=? AND review_after IS NOT NULL AND trim(review_after)!='' AND datetime(review_after)<datetime(?)`, []any{project, now.UTC().Format(time.RFC3339Nano)}, &out.OverdueReviews},
	}
	for _, item := range queries {
		if err := s.db.QueryRow(item.query, item.args...).Scan(item.dest); err != nil {
			return out, err
		}
	}
	return out, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
