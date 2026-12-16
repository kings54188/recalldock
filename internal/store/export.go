package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

func (s *Store) Export() (*ExportData, error) {
	return s.exportWithProjectScope("")
}

// ExportProject returns an export restricted to records relevant to a single
// normalized project. This avoids full-database exports when only one project
// needs to sync.
func (s *Store) ExportProject(project string) (*ExportData, error) {
	normalizedProject, _ := NormalizeProject(project)
	normalizedProject = strings.TrimSpace(normalizedProject)
	if normalizedProject == "" {
		return nil, fmt.Errorf("project is required")
	}
	return s.exportWithProjectScope(normalizedProject)
}

// ExportRelationMutations returns relation upsert mutations for non-orphaned
// relation rows whose source and target observations are available locally.
func (s *Store) ExportRelationMutations(project string) ([]SyncMutation, error) {
	normalizedProject, _ := NormalizeProject(project)
	normalizedProject = strings.TrimSpace(normalizedProject)

	query := `
		SELECT r.sync_id, r.source_id, r.target_id, r.relation, r.reason, r.evidence, r.confidence,
		       r.judgment_status, r.marked_by_actor, r.marked_by_kind, r.marked_by_model,
		       r.session_id, coalesce(nullif(src.project, ''), src_s.project, ''), r.created_at, r.updated_at
		FROM memory_relations r
		JOIN observations src ON src.sync_id = r.source_id AND src.deleted_at IS NULL
		JOIN observations tgt ON tgt.sync_id = r.target_id AND tgt.deleted_at IS NULL
		LEFT JOIN sessions src_s ON src_s.id = src.session_id
		LEFT JOIN sessions tgt_s ON tgt_s.id = tgt.session_id
		WHERE r.judgment_status != ?`
	args := []any{JudgmentStatusOrphaned}
	if normalizedProject != "" {
		query += ` AND coalesce(nullif(src.project, ''), src_s.project, '') = ?
			AND coalesce(nullif(tgt.project, ''), tgt_s.project, '') = ?`
		args = append(args, normalizedProject, normalizedProject)
	}
	query += ` ORDER BY r.created_at, r.sync_id`

	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, fmt.Errorf("export relation mutations: %w", err)
	}
	defer rows.Close()

	mutations := []SyncMutation{}
	for rows.Next() {
		var p syncRelationPayload
		if err := rows.Scan(
			&p.SyncID, &p.SourceID, &p.TargetID, &p.Relation, &p.Reason, &p.Evidence, &p.Confidence,
			&p.JudgmentStatus, &p.MarkedByActor, &p.MarkedByKind, &p.MarkedByModel,
			&p.SessionID, &p.Project, &p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("export relation mutations: scan: %w", err)
		}
		payload, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("export relation mutations: marshal %s: %w", p.SyncID, err)
		}
		mutations = append(mutations, SyncMutation{
			Entity:     SyncEntityRelation,
			EntityKey:  strings.TrimSpace(p.SyncID),
			Op:         SyncOpUpsert,
			Payload:    string(payload),
			Project:    strings.TrimSpace(p.Project),
			OccurredAt: p.UpdatedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("export relation mutations: rows: %w", err)
	}
	return mutations, nil
}

func (s *Store) exportWithProjectScope(project string) (*ExportData, error) {
	data := &ExportData{
		Version:    "0.1.0",
		ExportedAt: Now(),
	}

	sessionQuery := "SELECT id, project, directory, started_at, ended_at, summary FROM sessions"
	sessionArgs := []any{}
	if project != "" {
		sessionQuery += `
			WHERE project = ?
			   OR id IN (
				SELECT session_id FROM observations
				 WHERE ifnull(project, '') = ?
				    OR (ifnull(project, '') = '' AND session_id IN (SELECT id FROM sessions WHERE project = ?))
				UNION
				SELECT session_id FROM user_prompts
				 WHERE ifnull(project, '') = ?
				    OR (ifnull(project, '') = '' AND session_id IN (SELECT id FROM sessions WHERE project = ?))
			)`
		sessionArgs = append(sessionArgs, project, project, project, project, project)
	}
	sessionQuery += " ORDER BY started_at"

	// Sessions
	rows, err := s.queryItHook(s.db,
		sessionQuery,
		sessionArgs...,
	)
	if err != nil {
		return nil, fmt.Errorf("export sessions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sess Session
		if err := rows.Scan(&sess.ID, &sess.Project, &sess.Directory, &sess.StartedAt, &sess.EndedAt, &sess.Summary); err != nil {
			return nil, err
		}
		data.Sessions = append(data.Sessions, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Observations
	obsQuery := `SELECT ` + observationSelectColumns + `
	 FROM observations`
	obsArgs := []any{}
	if project != "" {
		obsQuery += `
			WHERE ifnull(project, '') = ?
			   OR (ifnull(project, '') = '' AND session_id IN (SELECT id FROM sessions WHERE project = ?))`
		obsArgs = append(obsArgs, project, project)
	}
	obsQuery += " ORDER BY id"
	obsRows, err := s.queryItHook(s.db, obsQuery, obsArgs...)
	if err != nil {
		return nil, fmt.Errorf("export observations: %w", err)
	}
	defer obsRows.Close()
	for obsRows.Next() {
		var o Observation
		if err := scanObservationRow(obsRows, &o); err != nil {
			return nil, err
		}
		data.Observations = append(data.Observations, o)
	}
	if err := obsRows.Err(); err != nil {
		return nil, err
	}

	// Prompts
	promptQuery := "SELECT id, ifnull(sync_id, '') as sync_id, session_id, content, ifnull(project, '') as project, created_at FROM user_prompts"
	promptArgs := []any{}
	if project != "" {
		promptQuery += `
			WHERE ifnull(project, '') = ?
			   OR (ifnull(project, '') = '' AND session_id IN (SELECT id FROM sessions WHERE project = ?))`
		promptArgs = append(promptArgs, project, project)
	}
	promptQuery += " ORDER BY id"
	promptRows, err := s.queryItHook(s.db, promptQuery, promptArgs...)
	if err != nil {
		return nil, fmt.Errorf("export prompts: %w", err)
	}
	defer promptRows.Close()
	for promptRows.Next() {
		var p Prompt
		if err := promptRows.Scan(&p.ID, &p.SyncID, &p.SessionID, &p.Content, &p.Project, &p.CreatedAt); err != nil {
			return nil, err
		}
		data.Prompts = append(data.Prompts, p)
	}
	if err := promptRows.Err(); err != nil {
		return nil, err
	}

	dependencyQuery := `
		SELECT d.id, d.sync_id,
		       ifnull(source.id, 0), d.source_observation_sync_id,
		       ifnull(dependent.id, 0), d.dependent_observation_sync_id,
		       d.project, ifnull(d.reason, ''), d.source_revision, d.status,
		       d.created_at, d.updated_at
		FROM memory_dependencies d
		LEFT JOIN observations source ON source.sync_id = d.source_observation_sync_id
		LEFT JOIN observations dependent ON dependent.sync_id = d.dependent_observation_sync_id`
	dependencyArgs := []any{}
	if project != "" {
		dependencyQuery += ` WHERE d.project = ?`
		dependencyArgs = append(dependencyArgs, project)
	}
	dependencyQuery += ` ORDER BY d.id`
	dependencyRows, err := s.queryItHook(s.db, dependencyQuery, dependencyArgs...)
	if err != nil {
		return nil, fmt.Errorf("export dependencies: %w", err)
	}
	defer dependencyRows.Close()
	for dependencyRows.Next() {
		var dependency MemoryDependency
		if err := scanMemoryDependency(dependencyRows, &dependency); err != nil {
			return nil, err
		}
		data.Dependencies = append(data.Dependencies, dependency)
	}
	if err := dependencyRows.Err(); err != nil {
		return nil, err
	}

	resourceDependencyQuery := `
		SELECT d.id, d.sync_id, d.source_ref,
		       ifnull(dependent.id, 0), d.dependent_observation_sync_id,
		       d.project, ifnull(d.reason, ''), d.status,
		       d.replacement_source_ref, d.created_at, d.updated_at
		FROM resource_dependencies d
		LEFT JOIN observations dependent ON dependent.sync_id = d.dependent_observation_sync_id`
	resourceDependencyArgs := []any{}
	if project != "" {
		resourceDependencyQuery += ` WHERE d.project = ?`
		resourceDependencyArgs = append(resourceDependencyArgs, project)
	}
	resourceDependencyQuery += ` ORDER BY d.id`
	resourceDependencyRows, err := s.queryItHook(s.db, resourceDependencyQuery, resourceDependencyArgs...)
	if err != nil {
		return nil, fmt.Errorf("export resource dependencies: %w", err)
	}
	defer resourceDependencyRows.Close()
	for resourceDependencyRows.Next() {
		var dependency ResourceDependency
		if err := scanResourceDependency(resourceDependencyRows, &dependency); err != nil {
			return nil, err
		}
		data.ResourceDependencies = append(data.ResourceDependencies, dependency)
	}
	if err := resourceDependencyRows.Err(); err != nil {
		return nil, err
	}

	identities, err := s.ListRegisteredProjects()
	if err != nil {
		return nil, err
	}
	for _, identity := range identities {
		if project == "" || identity.ID == project {
			data.ProjectIdentities = append(data.ProjectIdentities, identity)
		}
	}
	return data, nil
}

func (s *Store) Import(data *ExportData) (*ImportResult, error) {
	if data == nil {
		return nil, errors.New("import data is required")
	}
	var err error
	data, err = normalizeExchangeTimestamps(data)
	if err != nil {
		return nil, fmt.Errorf("import timestamps: %w", err)
	}
	tx, err := s.beginTxHook()
	if err != nil {
		return nil, fmt.Errorf("import: begin tx: %w", err)
	}
	defer tx.Rollback()

	result := &ImportResult{}
	pathsToRebuild := make(map[string][2]string)

	if err := importRegisteredProjects(tx, data.ProjectIdentities); err != nil {
		return nil, err
	}

	// Import sessions (skip duplicates)
	for _, sess := range data.Sessions {
		if isRegisteredProjectID(sess.Project) {
			var count int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM project_identities WHERE id=?`, sess.Project).Scan(&count); err != nil {
				return nil, err
			}
			if count != 1 {
				return nil, fmt.Errorf("%w: exchange lacks project identity", ErrUnknownRegisteredProject)
			}
		}
		var existingProject string
		lookupErr := tx.QueryRow(`SELECT ifnull(project, '') FROM sessions WHERE id = ?`, sess.ID).Scan(&existingProject)
		if lookupErr == nil && existingProject != sess.Project {
			return nil, fmt.Errorf("%w: session belongs to another project", ErrImportIdentityConflict)
		}
		if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
			return nil, fmt.Errorf("import session identity: %w", lookupErr)
		}
		res, err := s.execHook(tx,
			`INSERT OR IGNORE INTO sessions (id, project, directory, started_at, ended_at, summary)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			sess.ID, sess.Project, sess.Directory, sess.StartedAt, sess.EndedAt, sess.Summary,
		)
		if err != nil {
			return nil, fmt.Errorf("import session %s: %w", sess.ID, err)
		}
		n, _ := res.RowsAffected()
		result.SessionsImported += int(n)
	}

	// Import observations (use new IDs — AUTOINCREMENT)
	for _, obs := range data.Observations {
		memoryClass, err := resolveMemoryClass(obs.MemoryClass, obs.Type)
		if err != nil {
			return nil, fmt.Errorf("import observation %d: %w", obs.ID, err)
		}
		memoryPath, err := NormalizeMemoryPath(memoryClass, obs.MemoryPath)
		if err != nil {
			return nil, fmt.Errorf("import observation %d: %w", obs.ID, err)
		}
		summaryState, summaryRevision, err := normalizeSummaryFields(obs.Abstract, obs.Overview, obs.SummaryState, obs.SummaryRevision)
		if err != nil {
			return nil, fmt.Errorf("import observation %d: %w", obs.ID, err)
		}
		syncID, err := importSyncID(obs.SyncID, "obs", obs)
		if err != nil {
			return nil, err
		}
		obs.SyncID, obs.MemoryClass, obs.MemoryPath = syncID, memoryClass, memoryPath
		obs.SummaryState, obs.SummaryRevision = summaryState, summaryRevision
		obs.Scope = normalizeScope(obs.Scope)
		obs.TopicKey = nullableString(normalizeTopicKey(derefString(obs.TopicKey)))
		obs.RevisionCount = maxInt(obs.RevisionCount, 1)
		var tombstone int
		if err := tx.QueryRow(`SELECT count(*) FROM observation_tombstones WHERE sync_id=?`, syncID).Scan(&tombstone); err != nil {
			return nil, err
		}
		if tombstone != 0 {
			result.ObservationsSkipped++
			continue
		}
		if exists, err := s.importedObservationExistsTx(tx, obs); err != nil {
			return nil, fmt.Errorf("import observation %d: %w", obs.ID, err)
		} else if exists {
			result.ObservationsSkipped++
			continue
		}
		_, err = s.execHook(tx,
			`INSERT INTO observations (
				sync_id, session_id, type, memory_class, memory_path, abstract, overview,
				summary_state, summary_revision, stale_at, stale_reason, title, content,
				tool_name, project, scope, topic_key, normalized_hash, revision_count,
				duplicate_count, last_seen_at, review_after, recall_count, last_recall_at, created_at, updated_at, deleted_at, archived_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			syncID,
			obs.SessionID,
			obs.Type,
			memoryClass,
			nullableString(memoryPath),
			nullableString(obs.Abstract),
			nullableString(obs.Overview),
			summaryState,
			summaryRevision,
			obs.StaleAt,
			obs.StaleReason,
			obs.Title,
			obs.Content,
			obs.ToolName,
			obs.Project,
			normalizeScope(obs.Scope),
			nullableString(normalizeTopicKey(derefString(obs.TopicKey))),
			hashNormalized(obs.Content),
			maxInt(obs.RevisionCount, 1),
			maxInt(obs.DuplicateCount, 1),
			obs.LastSeenAt,
			obs.ReviewAfter,
			obs.RecallCount,
			obs.LastRecallAt,
			obs.CreatedAt,
			obs.UpdatedAt,
			obs.DeletedAt,
			obs.ArchivedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("import observation %d: %w", obs.ID, err)
		}
		project := derefString(obs.Project)
		key := project + "\x00" + normalizeScope(obs.Scope)
		pathsToRebuild[key] = [2]string{project, normalizeScope(obs.Scope)}
		result.ObservationsImported++
	}
	for _, pair := range pathsToRebuild {
		if err := s.rebuildMemoryNodesTx(tx, pair[0], pair[1]); err != nil {
			return nil, fmt.Errorf("import memory nodes: %w", err)
		}
	}

	for _, dependency := range data.Dependencies {
		if err := s.applyDependencyUpsertTx(tx, dependencyPayloadFromMemoryDependency(&dependency)); err != nil {
			return nil, fmt.Errorf("import dependency %s: %w", dependency.SyncID, err)
		}
		result.DependenciesImported++
	}
	for _, dependency := range data.ResourceDependencies {
		if err := s.applyResourceDependencyUpsertTx(tx, resourceDependencyPayloadFromResourceDependency(&dependency)); err != nil {
			return nil, fmt.Errorf("import resource dependency %s: %w", dependency.SyncID, err)
		}
		result.ResourceDependenciesImported++
	}

	// Import prompts
	for _, p := range data.Prompts {
		syncID, err := importSyncID(p.SyncID, "prompt", p)
		if err != nil {
			return nil, err
		}
		p.SyncID = syncID
		if exists, err := importedPromptExistsTx(tx, p); err != nil {
			return nil, err
		} else if exists {
			result.PromptsSkipped++
			continue
		}
		_, err = s.execHook(tx,
			`INSERT INTO user_prompts (sync_id, session_id, content, project, created_at)
			 VALUES (?, ?, ?, ?, ?)`,
			syncID, p.SessionID, p.Content, p.Project, p.CreatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("import prompt %d: %w", p.ID, err)
		}
		result.PromptsImported++
	}

	if err := s.commitHook(tx); err != nil {
		return nil, fmt.Errorf("import: commit: %w", err)
	}

	return result, nil
}

type ImportResult struct {
	SessionsImported             int `json:"sessions_imported"`
	ObservationsImported         int `json:"observations_imported"`
	ObservationsSkipped          int `json:"observations_skipped,omitempty"`
	PromptsImported              int `json:"prompts_imported"`
	PromptsSkipped               int `json:"prompts_skipped,omitempty"`
	DependenciesImported         int `json:"dependencies_imported"`
	ResourceDependenciesImported int `json:"resource_dependencies_imported"`
}

// ─── Sync Chunk Tracking ─────────────────────────────────────────────────────

// GetSyncedChunks returns local-target chunk IDs for backwards compatibility.
