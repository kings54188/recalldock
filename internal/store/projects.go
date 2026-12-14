package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
)

func (s *Store) ProjectExists(name string) (bool, error) {
	// Preserve exact raw keys, including Unicode that SQLite's ASCII-only
	// LOWER cannot fold. Normalized ASCII callers retain legacy case matching.
	normalized, _ := NormalizeProject(name)
	const query = `
SELECT 1 FROM (
  SELECT project FROM observations WHERE (project = ? OR LOWER(project) = ?) AND deleted_at IS NULL
  UNION ALL
  SELECT project FROM sessions WHERE project = ? OR LOWER(project) = ?
  UNION ALL
  SELECT project FROM user_prompts WHERE project = ? OR LOWER(project) = ?
  UNION ALL
  SELECT project FROM sync_enrolled_projects WHERE project = ? OR LOWER(project) = ?
  UNION ALL
  SELECT id AS project FROM project_identities WHERE id = ?
) LIMIT 1`
	var dummy int
	err := s.db.QueryRow(query, name, normalized, name, normalized, name, normalized, name, normalized, normalized).Scan(&dummy)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// ─── Context Formatting ─────────────────────────────────────────────────────

type MigrateResult struct {
	Migrated                    bool  `json:"migrated"`
	ObservationsUpdated         int64 `json:"observations_updated"`
	SessionsUpdated             int64 `json:"sessions_updated"`
	PromptsUpdated              int64 `json:"prompts_updated"`
	MemoryDependenciesUpdated   int64 `json:"memory_dependencies_updated"`
	ResourceDependenciesUpdated int64 `json:"resource_dependencies_updated"`
}

// MigrateProject keeps the legacy operator API while sharing the same
// ownership, active-binding and retired-key rules as explicit consolidation.
func (s *Store) MigrateProject(oldName, newName string) (*MigrateResult, error) {
	oldName = strings.TrimSpace(oldName)
	newName, _ = NormalizeProject(newName)
	if oldName == "" || newName == "" || oldName == newName {
		return &MigrateResult{}, nil
	}

	result := &MigrateResult{}
	err := s.withTx(func(tx *sql.Tx) error {
		normalizedOld, _ := NormalizeProject(oldName)
		variants := projectMergeSourceVariants(oldName, normalizedOld, newName)
		if len(variants) == 0 {
			return nil
		}
		args := make([]any, len(variants))
		for i, key := range variants {
			args[i] = key
		}
		// Preserve the two legacy response counters. All ownership updates
		// themselves go through the common merge transaction below.
		for _, entry := range []struct {
			table string
			count *int64
		}{
			{"memory_dependencies", &result.MemoryDependenciesUpdated},
			{"resource_dependencies", &result.ResourceDependenciesUpdated},
		} {
			if err := tx.QueryRow("SELECT count(*) FROM "+entry.table+" WHERE project IN ("+sqlPlaceholders(len(variants))+")", args...).Scan(entry.count); err != nil {
				return err
			}
		}
		merged := &MergeResult{Canonical: newName}
		if err := s.mergeProjectsTx(tx, []string{oldName}, newName, merged); err != nil {
			return err
		}
		result.Migrated = len(merged.SourcesMerged) > 0
		result.ObservationsUpdated = merged.ObservationsUpdated
		result.SessionsUpdated = merged.SessionsUpdated
		result.PromptsUpdated = merged.PromptsUpdated
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ─── Project Queries ──────────────────────────────────────────────────────────

// ProjectNameCount holds a project name and how many observations it has.
type ProjectNameCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// ListProjectNames returns all distinct project names from observations,
// ordered alphabetically. Used for fuzzy matching and consolidation.
func (s *Store) ListProjectNames() ([]string, error) {
	rows, err := s.queryItHook(s.db,
		`SELECT DISTINCT project FROM observations
		 WHERE project IS NOT NULL AND project != '' AND deleted_at IS NULL
		 ORDER BY project`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		results = append(results, name)
	}
	return results, rows.Err()
}

// ProjectStats holds aggregate statistics for a single project.
type ProjectStats struct {
	Name             string   `json:"name"`
	ObservationCount int      `json:"observation_count"`
	SessionCount     int      `json:"session_count"`
	PromptCount      int      `json:"prompt_count"`
	Directories      []string `json:"directories"` // unique directories from sessions
}

// ListProjectsWithStats returns all projects with aggregated counts.
// Ordered by observation count descending.
func (s *Store) ListProjectsWithStats() ([]ProjectStats, error) {
	// Observation counts per project
	obsRows, err := s.queryItHook(s.db,
		`SELECT project, COUNT(*) as cnt
		 FROM observations
		 WHERE project IS NOT NULL AND project != '' AND deleted_at IS NULL
		 GROUP BY project`,
	)
	if err != nil {
		return nil, fmt.Errorf("list projects obs: %w", err)
	}
	defer obsRows.Close()

	statsMap := make(map[string]*ProjectStats)
	for obsRows.Next() {
		var name string
		var cnt int
		if err := obsRows.Scan(&name, &cnt); err != nil {
			return nil, err
		}
		statsMap[name] = &ProjectStats{Name: name, ObservationCount: cnt}
	}
	if err := obsRows.Err(); err != nil {
		return nil, err
	}

	// Session counts + directories per project
	sessRows, err := s.queryItHook(s.db,
		`SELECT project, COUNT(*) as cnt, directory
		 FROM sessions
		 WHERE project IS NOT NULL AND project != ''
		 GROUP BY project, directory`,
	)
	if err != nil {
		return nil, fmt.Errorf("list projects sessions: %w", err)
	}
	defer sessRows.Close()

	type projDir struct {
		count int
		dirs  map[string]bool
	}
	sessData := make(map[string]*projDir)
	for sessRows.Next() {
		var name, dir string
		var cnt int
		if err := sessRows.Scan(&name, &cnt, &dir); err != nil {
			return nil, err
		}
		if sessData[name] == nil {
			sessData[name] = &projDir{dirs: make(map[string]bool)}
		}
		sessData[name].count += cnt
		if dir != "" {
			sessData[name].dirs[dir] = true
		}
	}
	if err := sessRows.Err(); err != nil {
		return nil, err
	}

	for name, sd := range sessData {
		if statsMap[name] == nil {
			statsMap[name] = &ProjectStats{Name: name}
		}
		statsMap[name].SessionCount = sd.count
		for d := range sd.dirs {
			statsMap[name].Directories = append(statsMap[name].Directories, d)
		}
	}

	// Prompt counts per project
	promptRows, err := s.queryItHook(s.db,
		`SELECT project, COUNT(*) as cnt
		 FROM user_prompts
		 WHERE project IS NOT NULL AND project != ''
		 GROUP BY project`,
	)
	if err != nil {
		return nil, fmt.Errorf("list projects prompts: %w", err)
	}
	defer promptRows.Close()

	for promptRows.Next() {
		var name string
		var cnt int
		if err := promptRows.Scan(&name, &cnt); err != nil {
			return nil, err
		}
		if statsMap[name] == nil {
			statsMap[name] = &ProjectStats{Name: name}
		}
		statsMap[name].PromptCount = cnt
	}
	if err := promptRows.Err(); err != nil {
		return nil, err
	}

	// Convert to slice, sorted by observation count descending
	results := make([]ProjectStats, 0, len(statsMap))
	for _, ps := range statsMap {
		results = append(results, *ps)
	}
	// Simple insertion sort — project lists are small
	for i := 1; i < len(results); i++ {
		for j := i; j > 0 && results[j].ObservationCount > results[j-1].ObservationCount; j-- {
			results[j], results[j-1] = results[j-1], results[j]
		}
	}

	return results, nil
}

// CountObservationsForProject returns the number of non-deleted observations
// for the given project name. Used by handleSave for the similar-project
// warning instead of the heavier ListProjectsWithStats.
func (s *Store) CountObservationsForProject(name string) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM observations WHERE project = ? AND deleted_at IS NULL`,
		name,
	).Scan(&count)
	return count, err
}

// MergeResult summarizes the result of merging multiple project name variants
// into a single canonical project name.
type MergeResult struct {
	Canonical                string   `json:"canonical"`
	SourcesMerged            []string `json:"sources_merged"`
	ObservationsUpdated      int64    `json:"observations_updated"`
	SessionsUpdated          int64    `json:"sessions_updated"`
	PromptsUpdated           int64    `json:"prompts_updated"`
	AssociatedRecordsUpdated int64    `json:"associated_records_updated"`
	ActivationsExpired       int64    `json:"activations_expired"`
	SyncRecordsUpdated       int64    `json:"sync_records_updated"`
	KeysRetired              int64    `json:"keys_retired"`
}

// ProjectMapping is an explicit, operator-reviewed project rename. It is not
// inferred from fuzzy names, directory basenames, or transitive groups.
type ProjectMapping struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

// ProjectMappingResult summarizes one atomic mapping manifest application.
type ProjectMappingResult struct {
	MappingsApplied          int      `json:"mappings_applied"`
	SourcesMerged            []string `json:"sources_merged"`
	Targets                  []string `json:"targets"`
	ObservationsUpdated      int64    `json:"observations_updated"`
	SessionsUpdated          int64    `json:"sessions_updated"`
	PromptsUpdated           int64    `json:"prompts_updated"`
	AssociatedRecordsUpdated int64    `json:"associated_records_updated"`
	ActivationsExpired       int64    `json:"activations_expired"`
	SyncRecordsUpdated       int64    `json:"sync_records_updated"`
	KeysRetired              int64    `json:"keys_retired"`
}

// ValidateProjectMappings validates and normalizes an explicit store-bound
// mapping set without changing the store. Preview and apply paths share this
// contract so an invalid manifest is never presented as ready to apply.
func (s *Store) ValidateProjectMappings(expectedStoreID string, mappings []ProjectMapping) ([]ProjectMapping, error) {
	identity, err := s.Identity()
	if err != nil {
		return nil, err
	}
	expectedStoreID = strings.TrimSpace(expectedStoreID)
	if expectedStoreID == "" {
		return nil, fmt.Errorf("%w: expected store_id is required", ErrInvalidProjectMapping)
	}
	if identity.StoreID != expectedStoreID {
		return nil, &StoreIdentityMismatchError{
			Expected: expectedStoreID,
			Actual:   identity.StoreID,
			Path:     identity.DatabasePath,
		}
	}
	if len(mappings) == 0 {
		return nil, fmt.Errorf("%w: at least one mapping is required", ErrInvalidProjectMapping)
	}
	if len(mappings) > 100 {
		return nil, fmt.Errorf("%w: at most 100 mappings may be applied at once", ErrInvalidProjectMapping)
	}

	sourceTargets := make(map[string]string)
	normalized := make([]ProjectMapping, 0, len(mappings))
	for _, mapping := range mappings {
		source := strings.TrimSpace(mapping.Source)
		normalizedSource, _ := NormalizeProject(source)
		target, _ := NormalizeProject(mapping.Target)
		source = strings.TrimSpace(source)
		target = strings.TrimSpace(target)
		if source == "" || target == "" {
			return nil, fmt.Errorf("%w: source and target are required", ErrInvalidProjectMapping)
		}
		if source == target {
			return nil, fmt.Errorf("%w: source %q equals target", ErrInvalidProjectMapping, source)
		}
		if previous, exists := sourceTargets[normalizedSource]; exists {
			return nil, fmt.Errorf("%w: source %q is mapped more than once (to %q and %q)", ErrInvalidProjectMapping, source, previous, target)
		}
		exists, err := s.ProjectExists(source)
		if err != nil {
			return nil, fmt.Errorf("validate mapping source %q: %w", source, err)
		}
		if !exists {
			var retiredTarget string
			err := s.db.QueryRow(`SELECT target FROM project_key_retirements WHERE source=? OR source=? LIMIT 1`, source, normalizedSource).Scan(&retiredTarget)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if retiredTarget != target {
				return nil, fmt.Errorf("%w: source project %q does not exist or has a different retired mapping", ErrInvalidProjectMapping, source)
			}
		}
		sourceTargets[normalizedSource] = target
		normalized = append(normalized, ProjectMapping{Source: source, Target: target})
	}
	for source, target := range sourceTargets {
		if _, targetIsSource := sourceTargets[target]; targetIsSource && source != target {
			return nil, fmt.Errorf("%w: transitive mapping %q -> %q is not allowed", ErrInvalidProjectMapping, source, target)
		}
	}
	if err := s.withTx(func(tx *sql.Tx) error {
		for _, mapping := range normalized {
			key, _ := NormalizeProject(mapping.Source)
			if err := s.validateProjectMergeTx(tx, projectMergeSourceVariants(mapping.Source, key, mapping.Target), mapping.Target); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidProjectMapping, err)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return normalized, nil
}

// ApplyProjectMappings validates an explicit store-bound mapping set and
// applies all entries in one transaction. Transitive mappings are rejected so
// a source can never move farther than the operator-approved edge.
func (s *Store) ApplyProjectMappings(expectedStoreID string, mappings []ProjectMapping) (*ProjectMappingResult, error) {
	normalized, err := s.ValidateProjectMappings(expectedStoreID, mappings)
	if err != nil {
		return nil, err
	}

	groups := make(map[string][]string)
	for _, mapping := range normalized {
		groups[mapping.Target] = append(groups[mapping.Target], mapping.Source)
	}

	targets := make([]string, 0, len(groups))
	for target := range groups {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	result := &ProjectMappingResult{MappingsApplied: len(normalized), Targets: targets}
	err = s.withTx(func(tx *sql.Tx) error {
		for _, target := range targets {
			sources := groups[target]
			sort.Strings(sources)
			mergeResult := &MergeResult{Canonical: target}
			if err := s.mergeProjectsTx(tx, sources, target, mergeResult); err != nil {
				return err
			}
			result.SourcesMerged = append(result.SourcesMerged, mergeResult.SourcesMerged...)
			result.ObservationsUpdated += mergeResult.ObservationsUpdated
			result.SessionsUpdated += mergeResult.SessionsUpdated
			result.PromptsUpdated += mergeResult.PromptsUpdated
			result.AssociatedRecordsUpdated += mergeResult.AssociatedRecordsUpdated
			result.ActivationsExpired += mergeResult.ActivationsExpired
			result.SyncRecordsUpdated += mergeResult.SyncRecordsUpdated
			result.KeysRetired += mergeResult.KeysRetired
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// MergeProjects migrates all records from each source project name into the
// canonical name. Sources that equal the canonical (after normalization) or
// have no records are silently skipped — the operation is idempotent.
// All updates are performed inside a single transaction for atomicity.
func (s *Store) MergeProjects(sources []string, canonical string) (*MergeResult, error) {
	canonical, _ = NormalizeProject(canonical)
	if canonical == "" {
		return nil, fmt.Errorf("canonical project name must not be empty")
	}

	result := &MergeResult{Canonical: canonical}
	err := s.withTx(func(tx *sql.Tx) error { return s.mergeProjectsTx(tx, sources, canonical, result) })
	if err != nil {
		return nil, err
	}

	return result, nil
}

func (s *Store) mergeProjectsTx(tx *sql.Tx, sources []string, canonical string, result *MergeResult) error {
	if err := s.validateProjectMergeTx(tx, nil, canonical); err != nil {
		return err
	}
	ownershipChanged := false
	seenSources := make(map[string]struct{})
	for _, srcInput := range sources {
		srcInput = strings.TrimSpace(srcInput)
		srcNormalized, _ := NormalizeProject(srcInput)
		if srcNormalized == "" || srcInput == canonical {
			continue
		}
		if _, seen := seenSources[srcInput]; seen {
			continue
		}
		seenSources[srcInput] = struct{}{}

		sourceVariants := projectMergeSourceVariants(srcInput, srcNormalized, canonical)
		if len(sourceVariants) == 0 {
			continue
		}
		if err := s.validateProjectMergeTx(tx, sourceVariants, canonical); err != nil {
			return err
		}
		before := result.ObservationsUpdated + result.SessionsUpdated + result.PromptsUpdated + result.AssociatedRecordsUpdated + result.ActivationsExpired + result.SyncRecordsUpdated

		placeholders := sqlPlaceholders(len(sourceVariants))
		args := make([]any, 0, len(sourceVariants)+1)
		args = append(args, canonical)
		for _, variant := range sourceVariants {
			args = append(args, variant)
		}

		res, err := s.execHook(tx, `UPDATE observations SET project = ? WHERE project IN (`+placeholders+`)`, args...)
		if err != nil {
			return fmt.Errorf("merge observations %q -> %q: %w", srcNormalized, canonical, err)
		}
		n, _ := res.RowsAffected()
		result.ObservationsUpdated += n

		res, err = s.execHook(tx, `UPDATE sessions SET project = ? WHERE project IN (`+placeholders+`)`, args...)
		if err != nil {
			return fmt.Errorf("merge sessions %q -> %q: %w", srcNormalized, canonical, err)
		}
		n, _ = res.RowsAffected()
		result.SessionsUpdated += n

		res, err = s.execHook(tx, `UPDATE user_prompts SET project = ? WHERE project IN (`+placeholders+`)`, args...)
		if err != nil {
			return fmt.Errorf("merge prompts %q -> %q: %w", srcNormalized, canonical, err)
		}
		n, _ = res.RowsAffected()
		result.PromptsUpdated += n
		if err := s.mergeProjectMetadataTx(tx, sourceVariants, canonical, result); err != nil {
			return err
		}
		changed := result.ObservationsUpdated+result.SessionsUpdated+result.PromptsUpdated+result.AssociatedRecordsUpdated+result.ActivationsExpired+result.SyncRecordsUpdated > before
		retired, err := s.retireMergedKeysTx(tx, sourceVariants, canonical, changed)
		if err != nil {
			return err
		}
		result.KeysRetired += retired
		if changed || retired > 0 {
			ownershipChanged = true
			label := srcNormalized
			if label == canonical {
				label = srcInput
			}
			result.SourcesMerged = append(result.SourcesMerged, label)
		}
	}
	return s.enqueueProjectSyncMutationsTx(tx, canonical, ownershipChanged)
}

// sqlPlaceholders returns a comma-separated list of parameter markers only.
// Values are still passed separately through query arguments; no user data is
// interpolated into SQL here.
func sqlPlaceholders(count int) string {
	return strings.TrimRight(strings.Repeat("?,", count), ",")
}

func projectMergeSourceVariants(rawSource, normalizedSource, canonical string) []string {
	seen := make(map[string]struct{})
	variants := make([]string, 0, 5)
	// Match both the historical raw project name and its normalized form so
	// legacy rows are migrated without reintroducing canonical-source churn.
	candidates := []string{strings.TrimSpace(rawSource), normalizedSource}
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || candidate == canonical {
			continue
		}
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		variants = append(variants, candidate)
	}
	return variants
}

// ─── Project Pruning ─────────────────────────────────────────────────────────

// PruneResult holds the outcome of pruning a single project.
type PruneResult struct {
	Project         string `json:"project"`
	SessionsDeleted int64  `json:"sessions_deleted"`
	PromptsDeleted  int64  `json:"prompts_deleted"`
}

// PruneProject removes all sessions and prompts for a project that has zero
// (non-deleted) observations. Returns an error if the project still has
// observations — the caller must verify first.
func (s *Store) PruneProject(project string) (*PruneResult, error) {
	if project == "" {
		return nil, fmt.Errorf("project name must not be empty")
	}

	// Safety check: refuse to prune if observations exist.
	count, err := s.CountObservationsForProject(project)
	if err != nil {
		return nil, fmt.Errorf("count observations: %w", err)
	}
	if count > 0 {
		return nil, fmt.Errorf("project %q still has %d observations — cannot prune", project, count)
	}
	// Name-keyed prune must not touch registered identities: their data may
	// live under several keys (legacy import names, registered IDs) and the
	// missing-root verification of `projects prune --project <ID>` is the only
	// safe removal path for those.
	var registered int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM project_identities WHERE id=? OR name=?`, project, project).Scan(&registered); err != nil {
		return nil, fmt.Errorf("check registered identity: %w", err)
	}
	if registered != 0 {
		return nil, fmt.Errorf("project %q matches a registered identity (id or name); use `projects prune --project <ID> --apply` after its bound roots are gone, or `projects consolidate`", project)
	}

	result := &PruneResult{Project: project}

	err = s.withTx(func(tx *sql.Tx) error {
		res, err := s.execHook(tx, `DELETE FROM user_prompts WHERE project = ?`, project)
		if err != nil {
			return fmt.Errorf("prune prompts: %w", err)
		}
		result.PromptsDeleted, _ = res.RowsAffected()

		res, err = s.execHook(tx, `DELETE FROM sessions WHERE project = ?`, project)
		if err != nil {
			return fmt.Errorf("prune sessions: %w", err)
		}
		result.SessionsDeleted, _ = res.RowsAffected()

		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// ─── Delete Project ───────────────────────────────────────────────────────────

// DeleteProjectResult summarises a cascade project deletion.
type DeleteProjectResult struct {
	Project             string `json:"project"`
	ObservationsDeleted int64  `json:"observations_deleted"`
	PromptsDeleted      int64  `json:"prompts_deleted"`
	SessionsDeleted     int64  `json:"sessions_deleted"`
	HardDelete          bool   `json:"hard_delete"`
}

// DeleteProject removes all data associated with a project in a single
// transaction.
//
// When hardDelete is true: observation rows are permanently removed, prompts
// are hard-deleted, and sessions are hard-deleted. memory_relations that
// reference any removed observation are marked orphaned (audit history).
//
// When hardDelete is false: observations are soft-deleted (deleted_at set),
// and prompts are hard-deleted. Sessions are NOT removed in this path because
// observations.session_id is a NOT NULL FK to sessions — removing sessions
// while soft-deleted observation rows still reference them would violate the FK
// constraint. The session rows remain and can be cleaned up with
// recalldock delete session <id> once the observations are purged.
//
// Returns ErrProjectNotFound when no sessions or observations exist for the
// given project name.
func (s *Store) DeleteProject(project string, hardDelete bool) (*DeleteProjectResult, error) {
	project = strings.TrimSpace(project)
	if project == "" {
		return nil, fmt.Errorf("project name must not be empty")
	}

	result := &DeleteProjectResult{Project: project, HardDelete: hardDelete}

	err := s.withTx(func(tx *sql.Tx) error {
		// Existence check: at least one session or observation must exist.
		var sessionCount int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM sessions WHERE project = ?`, project).Scan(&sessionCount); err != nil {
			return fmt.Errorf("delete project: count sessions: %w", err)
		}
		var obsCount int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM observations WHERE project = ?`, project).Scan(&obsCount); err != nil {
			return fmt.Errorf("delete project: count observations: %w", err)
		}
		if sessionCount == 0 && obsCount == 0 {
			return fmt.Errorf("%w: %q", ErrProjectNotFound, project)
		}

		if hardDelete {
			if err := validateSessionPromptOwnersTx(tx, project, ""); err != nil {
				return err
			}
		}
		if err := s.recordProjectDeletesTx(tx, project, hardDelete); err != nil {
			return err
		}
		// 1. Delete/soft-delete observations.
		if hardDelete {
			// Orphan memory_relations rows that reference any observation in this project.
			if _, err := s.execHook(tx, `
				UPDATE memory_relations
				SET judgment_status = 'orphaned',
				    updated_at      = datetime('now')
				WHERE source_id IN (SELECT sync_id FROM observations WHERE project = ?)
				   OR target_id IN (SELECT sync_id FROM observations WHERE project = ?)
			`, project, project); err != nil {
				return fmt.Errorf("delete project: orphan relations: %w", err)
			}
			res, err := s.execHook(tx, `DELETE FROM observations WHERE project = ?`, project)
			if err != nil {
				return fmt.Errorf("delete project: hard-delete observations: %w", err)
			}
			result.ObservationsDeleted, _ = res.RowsAffected()
		} else {
			res, err := s.execHook(tx, `
				UPDATE observations
				SET deleted_at = datetime('now'),
				    updated_at = datetime('now')
				WHERE project = ? AND deleted_at IS NULL
			`, project)
			if err != nil {
				return fmt.Errorf("delete project: soft-delete observations: %w", err)
			}
			result.ObservationsDeleted, _ = res.RowsAffected()
		}

		// 2. Delete prompts for the project (no soft-delete mechanism exists).
		res, err := s.execHook(tx, `DELETE FROM user_prompts WHERE project = ?`, project)
		if err != nil {
			return fmt.Errorf("delete project: delete prompts: %w", err)
		}
		result.PromptsDeleted, _ = res.RowsAffected()

		// 3. Delete sessions — only when hard-deleting, because observation rows
		//    reference sessions via a NOT NULL FK and soft-deleted rows are still
		//    present in the table.
		if hardDelete {
			res, err = s.execHook(tx, `DELETE FROM sessions WHERE project = ?`, project)
			if err != nil {
				return fmt.Errorf("delete project: delete sessions: %w", err)
			}
			result.SessionsDeleted, _ = res.RowsAffected()
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ─── Helpers ─────────────────────────────────────────────────────────────────
