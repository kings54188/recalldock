package store

import (
	"fmt"
	"strings"
)

func (s *Store) ProjectStats(project string) (*Stats, error) {
	project = s.canonicalProjectOrRaw(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return s.Stats()
	}
	stats := &Stats{Projects: []string{project}}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE LOWER(project) = ?`, project).Scan(&stats.TotalSessions); err != nil {
		return nil, fmt.Errorf("project stats sessions: %w", err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM observations WHERE deleted_at IS NULL AND LOWER(project) = ?`, project).Scan(&stats.TotalObservations); err != nil {
		return nil, fmt.Errorf("project stats observations: %w", err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM user_prompts WHERE LOWER(project) = ?`, project).Scan(&stats.TotalPrompts); err != nil {
		return nil, fmt.Errorf("project stats prompts: %w", err)
	}
	return stats, nil
}

func (s *Store) Stats() (*Stats, error) {
	stats := &Stats{Projects: []string{}}
	for _, count := range []struct {
		query  string
		target *int
	}{
		{"SELECT COUNT(*) FROM sessions", &stats.TotalSessions},
		{"SELECT COUNT(*) FROM observations WHERE deleted_at IS NULL", &stats.TotalObservations},
		{"SELECT COUNT(*) FROM user_prompts", &stats.TotalPrompts},
	} {
		if err := s.db.QueryRow(count.query).Scan(count.target); err != nil {
			return nil, fmt.Errorf("stats counts: %w", err)
		}
	}

	rows, err := s.queryItHook(s.db, "SELECT project FROM observations WHERE project IS NOT NULL AND project != '' AND deleted_at IS NULL GROUP BY project ORDER BY MAX(created_at) DESC")
	if err != nil {
		return nil, fmt.Errorf("stats projects: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("stats project row: %w", err)
		}
		stats.Projects = append(stats.Projects, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("stats project rows: %w", err)
	}
	return stats, nil
}

// MemoryClassificationStats returns read-only classification counts and legacy
// types that fell back to project memory because they are not in the
// deterministic classification map.
func (s *Store) MemoryClassificationStats(project string) (*MemoryClassificationStats, error) {
	project, _ = NormalizeProject(project)
	stats := &MemoryClassificationStats{ClassCounts: map[string]int{
		MemoryClassOperational: 0,
		MemoryClassUser:        0,
		MemoryClassAgent:       0,
		MemoryClassProject:     0,
	}}

	query := `
		SELECT o.memory_class, o.type, COUNT(*)
		FROM observations o
		LEFT JOIN sessions s ON s.id = o.session_id
		WHERE o.deleted_at IS NULL`
	args := []any{}
	if strings.TrimSpace(project) != "" {
		query += ` AND lower(coalesce(nullif(o.project, ''), s.project, '')) = ?`
		args = append(args, project)
	}
	query += ` GROUP BY o.memory_class, o.type ORDER BY lower(o.type), o.type`

	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, fmt.Errorf("memory classification stats: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var memoryClass, observationType string
		var count int
		if err := rows.Scan(&memoryClass, &observationType, &count); err != nil {
			return nil, fmt.Errorf("memory classification stats: scan: %w", err)
		}
		stats.Total += count
		stats.ClassCounts[memoryClass] += count
		if !IsKnownMemoryType(observationType) {
			stats.AmbiguousTypes = append(stats.AmbiguousTypes, MemoryClassificationTypeCount{
				Type:  observationType,
				Count: count,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory classification stats: rows: %w", err)
	}
	return stats, nil
}

// ─── Project Existence ───────────────────────────────────────────────────────

// ProjectExists returns true if the named project has at least one record in
// any of observations, sessions, prompts, or enrollment tables.
// Uses a single UNION ALL LIMIT 1 query for efficiency (REQ-315).
// The sync_enrolled_projects branch ensures a project enrolled via EnrollProject()
// without any other data is still recognized (JC1).
