package store

import (
	"database/sql"
	"errors"
	"fmt"
	"recalldock.local/recalldock/internal/timeutil"
	"strings"
	"time"
)

func (s *Store) AllObservations(project, scope string, limit int) ([]Observation, error) {
	if limit <= 0 {
		limit = s.cfg.MaxContextResults
	}

	query := `
		SELECT ` + observationSelectColumns + `
		FROM observations o
		WHERE o.deleted_at IS NULL
	`
	args := []any{}

	if project != "" {
		query += " AND o.project = ?"
		args = append(args, project)
	}
	if scope != "" {
		query += " AND o.scope = ?"
		args = append(args, normalizeScope(scope))
	}

	query += " ORDER BY datetime(o.created_at) DESC, o.id DESC LIMIT ?"
	args = append(args, limit)

	return s.queryObservations(query, args...)
}

// SessionObservations returns all observations for a specific session.
func (s *Store) SessionObservations(sessionID string, limit int) ([]Observation, error) {
	if limit <= 0 {
		limit = 200
	}

	query := `
		SELECT ` + observationSelectColumns + `
		FROM observations
		WHERE session_id = ? AND deleted_at IS NULL
		ORDER BY created_at ASC
		LIMIT ?
	`
	return s.queryObservations(query, sessionID, limit)
}

// ─── Observations ────────────────────────────────────────────────────────────

func (s *Store) AddObservation(p AddObservationParams) (int64, error) {
	mutation, err := s.prepareObservationMutation(p, false)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.withTx(func(tx *sql.Tx) error { var err error; id, err = mutation(tx); return err })
	if err != nil {
		return 0, err
	}
	return id, nil
}

func (s *Store) prepareObservationMutation(p AddObservationParams, strictNew bool) (func(*sql.Tx) (int64, error), error) {
	return s.prepareObservationMutationMode(p, strictNew, false)
}

// prepareHistoricalObservationMutation allows promoting an existing candidate
// whose originating project directory has since been renamed or deleted. The
// project identity and session already exist; requiring a live binding would
// permanently strand reviewed knowledge just because the checkout moved.
func (s *Store) prepareHistoricalObservationMutation(p AddObservationParams, strictNew bool) (func(*sql.Tx) (int64, error), error) {
	return s.prepareObservationMutationMode(p, strictNew, true)
}

func (s *Store) prepareObservationMutationMode(p AddObservationParams, strictNew, allowMissingDirectory bool) (func(*sql.Tx) (int64, error), error) {
	p.Project, _ = NormalizeProject(p.Project)
	if canonical, err := s.CanonicalProjectKey(p.Project); err != nil {
		return nil, err
	} else {
		p.Project = canonical
	}
	if session, err := s.GetSession(p.SessionID); err == nil {
		session.Project, _ = s.CanonicalProjectKey(session.Project)
		if isRegisteredProjectID(session.Project) {
			if p.Project == "" {
				p.Project = session.Project
			}
			if session.Project != p.Project {
				return nil, errors.New("registered memory project must match its session")
			}
			if !(allowMissingDirectory && directoryMissing(session.Directory)) {
				if err := s.validateRegisteredWrite(p.Project, session.Directory, SessionOriginUnknown); err != nil {
					return nil, err
				}
			}
		} else if isRegisteredProjectID(p.Project) {
			return nil, errors.New("registered memory requires a matching registered session")
		}
	} else if isRegisteredProjectID(p.Project) {
		return nil, errors.New("registered memory requires a matching registered session")
	}

	memoryClassExplicit := strings.TrimSpace(p.MemoryClass) != ""
	memoryClass, err := resolveMemoryClass(p.MemoryClass, p.Type)
	if err != nil {
		return nil, err
	}
	title := stripPrivateTags(p.Title)
	content := stripPrivateTags(p.Content)
	abstract := stripPrivateTags(p.Abstract)
	overview := stripPrivateTags(p.Overview)
	if len(content) > s.cfg.MaxObservationLength {
		content = truncateStoredUTF8(content, s.cfg.MaxObservationLength)
	}
	if len(overview) > s.cfg.MaxObservationLength {
		overview = truncateStoredUTF8(overview, s.cfg.MaxObservationLength)
	}
	memoryPath := strings.TrimSpace(p.MemoryPath)
	summaryState, summaryRevision, err := normalizeSummaryFields(abstract, overview, "", 0)
	if err != nil {
		return nil, err
	}
	summaryExplicit := strings.TrimSpace(abstract) != "" || strings.TrimSpace(overview) != ""
	scope := normalizeScope(p.Scope)
	normHash := hashNormalized(content)
	topicKey := normalizeTopicKey(p.TopicKey)

	var observationID int64
	mutation := func(tx *sql.Tx) error {
		var obs *Observation
		if topicKey != "" {
			var existingID int64
			err := tx.QueryRow(
				`SELECT id FROM observations
				 WHERE topic_key = ?
				   AND ifnull(project, '') = ifnull(?, '')
				   AND scope = ?
				   AND deleted_at IS NULL
				 ORDER BY datetime(updated_at) DESC, datetime(created_at) DESC
				 LIMIT 1`,
				topicKey, nullableString(p.Project), scope,
			).Scan(&existingID)
			if err == nil {
				if strictNew {
					return errors.New("topic already exists; use snapshot-checked memory update")
				}

				existing, err := s.getObservationTx(tx, existingID)
				if err != nil {
					return err
				}
				targetClass := existing.MemoryClass
				if memoryClassExplicit {
					targetClass = memoryClass
				}
				targetPath := existing.MemoryPath
				if strings.TrimSpace(p.MemoryPath) != "" {
					targetPath, err = NormalizeMemoryPath(targetClass, p.MemoryPath)
				} else if targetPath != "" {
					targetPath, err = NormalizeMemoryPath(targetClass, targetPath)
				}
				if err != nil {
					return err
				}
				targetAbstract, targetOverview := existing.Abstract, existing.Overview
				targetSummaryState, targetSummaryRevision := existing.SummaryState, existing.SummaryRevision
				var staleAt, staleReason any = existing.StaleAt, existing.StaleReason
				if summaryExplicit {
					targetAbstract, targetOverview = abstract, overview
					targetSummaryState = SummaryStateFresh
					targetSummaryRevision = existing.RevisionCount + 1
					staleAt, staleReason = nil, nil
				} else if existing.Abstract != "" || existing.Overview != "" {
					targetSummaryState = SummaryStateStale
					staleAt, staleReason = Now(), staleReasonContentChanged
				}
				if _, err := s.execHook(tx,
					`UPDATE observations
					 SET type = ?,
					     memory_class = ?,
					     memory_path = ?,
					     abstract = ?,
					     overview = ?,
					     summary_state = ?,
					     summary_revision = ?,
					     stale_at = ?,
					     stale_reason = ?,
					     title = ?,
					     content = ?,
					     tool_name = ?,
					     topic_key = ?,
					     normalized_hash = ?,
					     review_after = NULL,
					     archived_at = NULL,
					     revision_count = revision_count + 1,
					     last_seen_at = datetime('now'),
					     updated_at = datetime('now')
					 WHERE id = ?`,
					p.Type,
					targetClass,
					nullableString(targetPath),
					nullableString(targetAbstract),
					nullableString(targetOverview),
					targetSummaryState,
					targetSummaryRevision,
					staleAt,
					staleReason,
					title,
					content,
					nullableString(p.ToolName),
					nullableString(topicKey),
					normHash,
					existingID,
				); err != nil {
					return err
				}
				obs, err = s.getObservationTx(tx, existingID)
				if err != nil {
					return err
				}
				observationID = existingID
				if err := s.rebuildMemoryNodesTx(tx, derefString(obs.Project), obs.Scope); err != nil {
					return err
				}
				return s.enqueueSyncMutationTx(tx, SyncEntityObservation, obs.SyncID, SyncOpUpsert, observationPayloadFromObservation(obs))
			}
			if err != sql.ErrNoRows {
				return err
			}
		}

		if !strictNew {
			window := dedupeWindowExpression(s.cfg.DedupeWindow)
			var existingID int64
			err := tx.QueryRow(
				`SELECT id FROM observations
			 WHERE normalized_hash = ?
			   AND ifnull(project, '') = ifnull(?, '')
			   AND scope = ?
			   AND type = ?
			   AND title = ?
			   AND deleted_at IS NULL
			   AND datetime(created_at) >= datetime('now', ?)
			 ORDER BY created_at DESC
			 LIMIT 1`,
				normHash, nullableString(p.Project), scope, p.Type, title, window,
			).Scan(&existingID)
			if err == nil {
				existing, err := s.getObservationTx(tx, existingID)
				if err != nil {
					return err
				}
				targetClass := existing.MemoryClass
				if memoryClassExplicit {
					targetClass = memoryClass
				}
				targetPath := existing.MemoryPath
				if strings.TrimSpace(p.MemoryPath) != "" {
					targetPath, err = NormalizeMemoryPath(targetClass, p.MemoryPath)
				} else if targetPath != "" {
					targetPath, err = NormalizeMemoryPath(targetClass, targetPath)
				}
				if err != nil {
					return err
				}
				targetAbstract, targetOverview := existing.Abstract, existing.Overview
				targetSummaryState, targetSummaryRevision := existing.SummaryState, existing.SummaryRevision
				if summaryExplicit {
					targetAbstract, targetOverview = abstract, overview
					targetSummaryState = SummaryStateFresh
					targetSummaryRevision = maxInt(existing.RevisionCount, 1)
				}
				if _, err := s.execHook(tx,
					`UPDATE observations
				 SET duplicate_count = duplicate_count + 1,
				     memory_class = ?,
				     memory_path = ?,
				     abstract = ?,
				     overview = ?,
				     summary_state = ?,
				     summary_revision = ?,
				     stale_at = CASE WHEN ? THEN NULL ELSE stale_at END,
				     stale_reason = CASE WHEN ? THEN NULL ELSE stale_reason END,
				     last_seen_at = datetime('now'),
				     updated_at = datetime('now')
				 WHERE id = ?`,
					targetClass,
					nullableString(targetPath),
					nullableString(targetAbstract),
					nullableString(targetOverview),
					targetSummaryState,
					targetSummaryRevision,
					summaryExplicit,
					summaryExplicit,
					existingID,
				); err != nil {
					return err
				}
				obs, err = s.getObservationTx(tx, existingID)
				if err != nil {
					return err
				}
				observationID = existingID
				if err := s.rebuildMemoryNodesTx(tx, derefString(obs.Project), obs.Scope); err != nil {
					return err
				}
				return s.enqueueSyncMutationTx(tx, SyncEntityObservation, obs.SyncID, SyncOpUpsert, observationPayloadFromObservation(obs))
			}
			if err != sql.ErrNoRows {
				return err
			}

		}

		syncID := newSyncID("obs")
		memoryPath, err = NormalizeMemoryPath(memoryClass, memoryPath)
		if err != nil {
			return err
		}
		res, err := s.execHook(tx,
			`INSERT INTO observations (
				sync_id, session_id, type, memory_class, memory_path, abstract, overview,
				summary_state, summary_revision, title, content, tool_name, project, scope,
				topic_key, normalized_hash, revision_count, duplicate_count, last_seen_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 1, datetime('now'), datetime('now'))`,
			syncID, p.SessionID, p.Type, memoryClass, nullableString(memoryPath), nullableString(abstract), nullableString(overview),
			summaryState, summaryRevision, title, content,
			nullableString(p.ToolName), nullableString(p.Project), scope, nullableString(topicKey), normHash,
		)
		if err != nil {
			return err
		}
		observationID, err = res.LastInsertId()
		if err != nil {
			return err
		}

		// Populate review_after for types that have a configured decay offset.
		// expires_at is intentionally NULL for all types in Phase 1.
		// This UPDATE runs only for NEW inserts (not topic_key revisions or deduplication).
		if months, ok := decayReviewAfterMonths[p.Type]; ok {
			reviewAfter := time.Now().UTC().AddDate(0, months, 0).Format("2006-01-02 15:04:05")
			if _, err := s.execHook(tx,
				`UPDATE observations SET review_after = ? WHERE id = ?`,
				reviewAfter, observationID,
			); err != nil {
				return fmt.Errorf("set review_after: %w", err)
			}
		}

		obs, err = s.getObservationTx(tx, observationID)
		if err != nil {
			return err
		}
		if err := s.rebuildMemoryNodesTx(tx, derefString(obs.Project), obs.Scope); err != nil {
			return err
		}
		return s.enqueueSyncMutationTx(tx, SyncEntityObservation, obs.SyncID, SyncOpUpsert, observationPayloadFromObservation(obs))
	}
	return func(tx *sql.Tx) (int64, error) { err := mutation(tx); return observationID, err }, nil
}

func (s *Store) RecentObservations(project, scope string, limit int) ([]Observation, error) {
	// Normalize project filter for case-insensitive matching
	project, _ = NormalizeProject(project)

	if limit <= 0 {
		limit = s.cfg.MaxContextResults
	}

	query := `
		SELECT ` + observationSelectColumns + `
		FROM observations o
		WHERE o.deleted_at IS NULL AND o.archived_at IS NULL
	`
	args := []any{}

	if project != "" {
		query += " AND LOWER(o.project) = ?"
		args = append(args, project)
	}
	if scope != "" {
		query += " AND o.scope = ?"
		args = append(args, normalizeScope(scope))
	}

	query += " ORDER BY datetime(o.created_at) DESC, o.id DESC LIMIT ?"
	args = append(args, limit)

	return s.queryObservations(query, args...)
}

// ObservationsCreatedBetween returns active, non-deleted observations for an
// explicit project and optional half-open creation-time range. Filtering is
// performed in SQLite before the result limit so older in-range memories are
// not displaced by newer out-of-range rows.
func (s *Store) ObservationsCreatedBetween(project, since, until string, limit int) ([]Observation, error) {
	project, _ = NormalizeProject(project)
	if project == "" {
		return nil, errProjectRequired
	}
	if limit <= 0 {
		limit = s.cfg.MaxContextResults
	}
	query := `SELECT ` + observationSelectColumns + `
		FROM observations o
		WHERE o.deleted_at IS NULL AND o.archived_at IS NULL AND LOWER(o.project) = ?`
	args := []any{project}
	if since != "" {
		query += ` AND datetime(o.created_at) >= datetime(?)`
		args = append(args, since)
	}
	if until != "" {
		query += ` AND datetime(o.created_at) < datetime(?)`
		args = append(args, until)
	}
	query += ` ORDER BY datetime(o.created_at) DESC, o.id DESC LIMIT ?`
	args = append(args, limit)
	return s.queryObservations(query, args...)
}

func (s *Store) PinnedObservations(project, scope string) ([]Observation, error) {
	project, _ = NormalizeProject(project)

	query := `
		SELECT ` + observationSelectColumns + `
		FROM observations o
		WHERE o.deleted_at IS NULL AND o.archived_at IS NULL AND o.pinned = 1
	`
	args := []any{}

	if project != "" {
		query += " AND LOWER(o.project) = ?"
		args = append(args, project)
	}
	if scope != "" {
		query += " AND o.scope = ?"
		args = append(args, normalizeScope(scope))
	}

	query += " ORDER BY datetime(o.created_at) DESC, o.id DESC"
	return s.queryObservations(query, args...)
}

func (s *Store) PinObservation(id int64) error {
	return s.setObservationPinned(id, true)
}

func (s *Store) UnpinObservation(id int64) error {
	return s.setObservationPinned(id, false)
}

func (s *Store) setObservationPinned(id int64, pinned bool) error {
	value := 0
	if pinned {
		value = 1
	}
	res, err := s.execHook(s.db, `UPDATE observations SET pinned = ? WHERE id = ? AND deleted_at IS NULL`, value, id)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrObservationNotFound
	}
	return nil
}

func (s *Store) recentUnpinnedObservations(project, scope string, limit int) ([]Observation, error) {
	project, _ = NormalizeProject(project)
	if limit <= 0 {
		limit = s.cfg.MaxContextResults
	}

	query := `
		SELECT ` + observationSelectColumns + `
		FROM observations o
		WHERE o.deleted_at IS NULL AND o.archived_at IS NULL AND o.pinned = 0
	`
	args := []any{}
	if project != "" {
		query += " AND LOWER(o.project) = ?"
		args = append(args, project)
	}
	if scope != "" {
		query += " AND o.scope = ?"
		args = append(args, normalizeScope(scope))
	}
	query += " ORDER BY datetime(o.created_at) DESC, o.id DESC LIMIT ?"
	args = append(args, limit)
	return s.queryObservations(query, args...)
}

// ObservationsNeedingReview returns non-deleted observations that are stale or
// whose review_after timestamp has passed.
// An empty project searches all projects, matching existing browse/search conventions.
func (s *Store) ObservationsNeedingReview(project string, limit int, status string) ([]Observation, error) {
	project = s.canonicalProjectOrRaw(project)
	if status != "" && status != "active" && status != "stale" {
		return nil, fmt.Errorf("review status must be active or stale")
	}
	if limit <= 0 {
		limit = s.cfg.MaxContextResults
	}
	query := `
		SELECT ` + observationSelectColumns + `
		FROM observations o
		WHERE o.deleted_at IS NULL AND o.archived_at IS NULL
		  AND (
			o.stale_at IS NOT NULL
			OR (o.review_after IS NOT NULL AND datetime(o.review_after) <= datetime('now'))
		  )
	`
	args := []any{}
	if project != "" {
		query += " AND LOWER(o.project) = ?"
		args = append(args, project)
	}
	if status == "active" {
		query += " AND o.stale_at IS NULL"
	} else if status == "stale" {
		query += " AND o.stale_at IS NOT NULL"
	}
	query += " ORDER BY datetime(COALESCE(o.stale_at, o.review_after)) ASC, o.id ASC LIMIT ?"
	args = append(args, limit)

	return s.queryObservations(query, args...)
}

// MarkReviewed resets an observation's review_after using its type's configured decay offset.
// Types without a decay offset return to a NULL review_after value.
// This lifecycle reset is intentionally local-only until the sync wire format includes review_after.
//
// It also clears a stale summary that was caused by a content change, because
// otherwise the operation did not do the one thing an operator needs from it.
// When an edit changes content but leaves the abstract in place, the row is
// marked stale (stale_at set, summary_state "stale", reason
// "observation_content_changed") and default retrieval excludes it. Marking such
// a memory reviewed used to touch only review_after, so the memory stayed
// invisible no matter how often it was reviewed: a content edit made it
// disappear for good while the CLI reported success.
//
// The scope is deliberately narrow. A stale marker whose reason is a dependency
// change is NOT cleared here: a dependency going stale means the memory may
// contradict a source it derives from, and only re-reading that source resolves
// it. Clearing it on review would hide a real conflict, and the dependency
// review flow asserts this ("mark_reviewed must not clear dependency stale
// state"). So only the content-change reason is cleared.
func (s *Store) MarkReviewed(id int64) error {
	return s.withTx(func(tx *sql.Tx) error {
		obs, err := s.getObservationTx(tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrObservationNotFound
		}
		if err != nil {
			return err
		}

		var reviewAfter any
		if months, ok := decayReviewAfterMonths[obs.Type]; ok {
			reviewAfter = time.Now().UTC().AddDate(0, months, 0).Format("2006-01-02 15:04:05")
		}
		// review_after is always reset: that is the operation's original contract
		// and what resolves a memory whose review window merely elapsed.
		if _, err := s.execHook(tx, `UPDATE observations SET review_after = ?, updated_at = datetime('now') WHERE id = ? AND deleted_at IS NULL`, reviewAfter, id); err != nil {
			return err
		}
		// Clearing a stale summary is narrower: only a content-change stale marker is
		// resolved by review. Dependency-driven staleness still needs its source to
		// be re-read, so its row is deliberately untouched here.
		if _, err := s.execHook(tx, `UPDATE observations
			SET summary_state = ?, summary_revision = revision_count,
			    stale_at = NULL, stale_reason = NULL
			WHERE id = ? AND deleted_at IS NULL
			  AND summary_state = ? AND stale_reason = ?`,
			SummaryStateFresh, id, SummaryStateStale, staleReasonContentChanged); err != nil {
			return err
		}
		return nil
	})
}

// ─── User Prompts ────────────────────────────────────────────────────────────

func (s *Store) GetObservation(id int64) (*Observation, error) {
	row := s.db.QueryRow(
		`SELECT `+observationSelectColumns+`
		 FROM observations WHERE id = ? AND deleted_at IS NULL`, id,
	)
	var o Observation
	if err := scanObservationRow(row, &o); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrObservationNotFound
		}
		return nil, err
	}
	return &o, nil
}

func (s *Store) UpdateObservation(id int64, p UpdateObservationParams) (*Observation, error) {
	var updated *Observation
	err := s.withTx(func(tx *sql.Tx) error { var err error; updated, err = s.updateObservationTx(tx, id, p); return err })
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// Shared by trusted legacy callers and the snapshot-checked operator boundary.
// Edits preserve lifecycle state: archived memories stay archived and
// review_after is changed only by explicit review actions.
// Identical patches return the current row without a revision.
func (s *Store) updateObservationTx(tx *sql.Tx, id int64, p UpdateObservationParams) (*Observation, error) {
	obs, err := s.getObservationTx(tx, id)
	if err != nil {
		return nil, err
	}

	typ := obs.Type
	memoryClass := obs.MemoryClass
	memoryPath := obs.MemoryPath
	abstract := obs.Abstract
	overview := obs.Overview
	title := obs.Title
	content := obs.Content
	project := derefString(obs.Project)
	scope := obs.Scope
	topicKey := derefString(obs.TopicKey)

	if p.Type != nil {
		typ = *p.Type
	}
	if p.MemoryClass != nil {
		memoryClass, err = normalizeMemoryClass(*p.MemoryClass)
		if err != nil {
			return nil, err
		}
	}
	if p.MemoryPath != nil {
		memoryPath = *p.MemoryPath
	}
	memoryPath, err = NormalizeMemoryPath(memoryClass, memoryPath)
	if err != nil {
		return nil, err
	}
	if p.Abstract != nil {
		abstract = stripPrivateTags(*p.Abstract)
	}
	if p.Overview != nil {
		overview = stripPrivateTags(*p.Overview)
		if len(overview) > s.cfg.MaxObservationLength {
			overview = truncateStoredUTF8(overview, s.cfg.MaxObservationLength)
		}
	}
	if p.Title != nil {
		title = stripPrivateTags(*p.Title)
	}
	if p.Content != nil {
		content = stripPrivateTags(*p.Content)
		if len(content) > s.cfg.MaxObservationLength {
			content = truncateStoredUTF8(content, s.cfg.MaxObservationLength)
		}
	}
	if p.Project != nil {
		project, _ = NormalizeProject(*p.Project)
	}
	if p.Scope != nil {
		scope = normalizeScope(*p.Scope)
	}
	if p.TopicKey != nil {
		topicKey = normalizeTopicKey(*p.TopicKey)
	}

	if (p.Archived == nil || *p.Archived == (obs.ArchivedAt != nil)) && typ == obs.Type && memoryClass == obs.MemoryClass && memoryPath == obs.MemoryPath &&
		abstract == obs.Abstract && overview == obs.Overview && title == obs.Title && content == obs.Content &&
		project == derefString(obs.Project) && scope == obs.Scope && topicKey == derefString(obs.TopicKey) &&
		(!(p.Abstract != nil || p.Overview != nil) || obs.SummaryState == SummaryStateFresh && obs.SummaryRevision == obs.RevisionCount) {
		return obs, nil
	}

	summaryState := obs.SummaryState
	summaryRevision := obs.SummaryRevision
	staleAt := obs.StaleAt
	staleReason := obs.StaleReason
	summaryProvided := p.Abstract != nil || p.Overview != nil
	if summaryProvided {
		summaryState, summaryRevision, err = normalizeSummaryFields(abstract, overview, "", obs.RevisionCount+1)
		if err != nil {
			return nil, err
		}
	} else if typ != obs.Type || title != obs.Title || content != obs.Content {
		if strings.TrimSpace(obs.Abstract) != "" || strings.TrimSpace(obs.Overview) != "" {
			summaryState = SummaryStateStale
			if staleAt == nil {
				now, reason := Now(), staleReasonContentChanged
				staleAt, staleReason = &now, &reason
			}
		}
	}
	archivedAt := obs.ArchivedAt
	if p.Archived != nil && !*p.Archived {
		archivedAt = nil
	}
	if p.Archived != nil && *p.Archived && obs.ArchivedAt == nil {
		if obs.Pinned || isProtectedMemoryClass(obs.MemoryClass) {
			return nil, errors.New("protected memory cannot be archived")
		}
		now := Now()
		archivedAt = &now
	}
	if p.Archived != nil && summaryState == SummaryStateFresh && summaryRevision == obs.RevisionCount {
		summaryRevision = obs.RevisionCount + 1
	}
	contentRecomputed := content != obs.Content && p.Archived == nil
	if contentRecomputed {
		if err := s.rebindIncomingDependenciesTx(tx, obs.SyncID, true); err != nil {
			return nil, err
		}
	}
	sourcesValid, err := observationSourcesValidTx(tx, obs.SyncID)
	if err != nil {
		return nil, err
	}
	if !sourcesValid && staleAt == nil {
		now, reason := Now(), "source_dependencies_unresolved"
		staleAt, staleReason = &now, &reason
	}
	if sourcesValid && summaryState != SummaryStateStale &&
		(contentRecomputed || summaryProvided && obs.SummaryState == SummaryStateStale) {
		staleAt, staleReason = nil, nil
	}

	if _, err := s.execHook(tx,
		`UPDATE observations
		 SET type = ?,
		     memory_class = ?,
		     memory_path = ?,
		     abstract = ?,
		     overview = ?,
		     summary_state = ?,
		     summary_revision = ?,
		     stale_at = ?,
		     stale_reason = ?,
		     title = ?,
		     content = ?,
		     project = ?,
		     scope = ?,
		     topic_key = ?,
		     normalized_hash = ?,
		     archived_at = ?,
		     revision_count = revision_count + 1,
		     updated_at = datetime('now')
		 WHERE id = ? AND deleted_at IS NULL`,
		typ,
		memoryClass,
		nullableString(memoryPath),
		nullableString(abstract),
		nullableString(overview),
		summaryState,
		summaryRevision,
		staleAt,
		staleReason,
		title,
		content,
		nullableString(project),
		scope,
		nullableString(topicKey),
		hashNormalized(content),
		archivedAt,
		id,
	); err != nil {
		return nil, err
	}

	updated, err := s.getObservationTx(tx, id)
	if err != nil {
		return nil, err
	}
	if err := s.rebuildMemoryNodesTx(tx, derefString(obs.Project), obs.Scope); err != nil {
		return nil, err
	}
	if derefString(obs.Project) != derefString(updated.Project) || obs.Scope != updated.Scope {
		if err := s.rebuildMemoryNodesTx(tx, derefString(updated.Project), updated.Scope); err != nil {
			return nil, err
		}
	}
	if err := s.enqueueSyncMutationTx(tx, SyncEntityObservation, updated.SyncID, SyncOpUpsert, observationPayloadFromObservation(updated)); err != nil {
		return nil, err
	}
	if err := s.invalidateDependentsTx(tx, updated.SyncID, updated.SyncID, updated.RevisionCount, "source_updated", true); err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *Store) DeleteObservation(id int64, hardDelete bool) error {
	return s.withTx(func(tx *sql.Tx) error {
		var obs *Observation
		var err error
		if hardDelete {
			row := tx.QueryRow(`SELECT `+observationSelectColumns+` FROM observations WHERE id=?`, id)
			obs = &Observation{}
			err = scanObservationRow(row, obs)
		} else {
			obs, err = s.getObservationTx(tx, id)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return ErrObservationNotFound
		}
		if err != nil {
			return err
		}
		if err := s.invalidateDependentsTx(tx, obs.SyncID, obs.SyncID, obs.RevisionCount, "source_deleted", true); err != nil {
			return err
		}

		deletedAt := Now()
		if _, err := s.execHook(tx, `INSERT INTO observation_tombstones(sync_id,session_id,project,deleted_at)
			VALUES(?,?,?,?) ON CONFLICT(sync_id) DO UPDATE SET deleted_at=excluded.deleted_at`, obs.SyncID, obs.SessionID, obs.Project, deletedAt); err != nil {
			return err
		}
		if hardDelete {
			if _, err := s.execHook(tx, `DELETE FROM observations WHERE id = ?`, id); err != nil {
				return err
			}
			// ── Phase: memory-conflict-surfacing — C.11 ──────────────────────
			// Orphan any memory_relations rows that reference this observation's
			// sync_id (as source or target). Relations are never cascade-deleted;
			// they become audit history with judgment_status='orphaned'.
			if obs.SyncID != "" {
				if _, err := s.execHook(tx, `
					UPDATE memory_relations
					SET judgment_status = 'orphaned',
					    updated_at      = datetime('now')
					WHERE source_id = ? OR target_id = ?
				`, obs.SyncID, obs.SyncID); err != nil {
					return fmt.Errorf("orphan memory_relations after hard-delete: %w", err)
				}
			}
		} else {
			if _, err := s.execHook(tx,
				`UPDATE observations
				 SET deleted_at = datetime('now'),
				     updated_at = datetime('now')
				 WHERE id = ? AND deleted_at IS NULL`,
				id,
			); err != nil {
				return err
			}
			if err := tx.QueryRow(`SELECT deleted_at FROM observations WHERE id = ?`, id).Scan(&deletedAt); err != nil {
				return err
			}
		}
		if err := s.rebuildMemoryNodesTx(tx, derefString(obs.Project), obs.Scope); err != nil {
			return err
		}

		return s.enqueueSyncMutationTx(tx, SyncEntityObservation, obs.SyncID, SyncOpDelete, syncObservationPayload{
			SyncID:     obs.SyncID,
			SessionID:  obs.SessionID,
			Project:    obs.Project,
			Deleted:    true,
			DeletedAt:  &deletedAt,
			HardDelete: hardDelete,
		})
	})
}

// ─── Timeline ────────────────────────────────────────────────────────────────
//
// Timeline provides chronological context around a specific observation.
// Given an observation ID, it returns N observations before and M after,
// all within the same session. This is the "progressive disclosure" pattern
// from claude-mem — agents first search, then use timeline to drill into
// the chronological neighborhood of a result.

func (s *Store) Timeline(observationID int64, before, after int) (*TimelineResult, error) {
	if before < 0 {
		before = 5
	}
	if after < 0 {
		after = 5
	}

	// 1. Get the focus observation
	focus, err := s.GetObservation(observationID)
	if err != nil {
		return nil, fmt.Errorf("timeline: observation #%d: %w", observationID, err)
	}

	// 2. Get session info
	session, err := s.GetSession(focus.SessionID)
	if err != nil {
		// Session might be missing for manual-save observations — non-fatal
		session = nil
	}
	owner := derefString(focus.Project)
	if session != nil && owner != "" && session.Project != "" && session.Project != owner {
		return nil, errors.New("timeline: anchor/session project mismatch; review the legacy identity mapping")
	}

	// 3. Get observations BEFORE the focus (same session, older, chronological order)
	beforeRows, err := s.queryItHook(s.db, `
		SELECT id, session_id, type, memory_class, ifnull(memory_path, ''), ifnull(abstract, ''), ifnull(overview, ''),
		       summary_state, summary_revision, stale_at, stale_reason, title, content, tool_name, project,
		       scope, topic_key, revision_count, duplicate_count, last_seen_at, created_at, updated_at, deleted_at
		FROM observations
		WHERE session_id = ? AND id < ? AND deleted_at IS NULL AND archived_at IS NULL AND ifnull(project,'')=?
		ORDER BY id DESC
		LIMIT ?
	`, focus.SessionID, observationID, owner, before)
	if err != nil {
		return nil, fmt.Errorf("timeline: before query: %w", err)
	}
	defer beforeRows.Close()

	var beforeEntries []TimelineEntry
	for beforeRows.Next() {
		var e TimelineEntry
		if err := beforeRows.Scan(
			&e.ID, &e.SessionID, &e.Type, &e.MemoryClass, &e.MemoryPath, &e.Abstract, &e.Overview,
			&e.SummaryState, &e.SummaryRevision, &e.StaleAt, &e.StaleReason, &e.Title, &e.Content,
			&e.ToolName, &e.Project, &e.Scope, &e.TopicKey, &e.RevisionCount, &e.DuplicateCount, &e.LastSeenAt,
			&e.CreatedAt, &e.UpdatedAt, &e.DeletedAt,
		); err != nil {
			return nil, err
		}
		beforeEntries = append(beforeEntries, e)
	}
	if err := beforeRows.Err(); err != nil {
		return nil, err
	}
	// Reverse to get chronological order (oldest first)
	for i, j := 0, len(beforeEntries)-1; i < j; i, j = i+1, j-1 {
		beforeEntries[i], beforeEntries[j] = beforeEntries[j], beforeEntries[i]
	}

	// 4. Get observations AFTER the focus (same session, newer, chronological order)
	afterRows, err := s.queryItHook(s.db, `
		SELECT id, session_id, type, memory_class, ifnull(memory_path, ''), ifnull(abstract, ''), ifnull(overview, ''),
		       summary_state, summary_revision, stale_at, stale_reason, title, content, tool_name, project,
		       scope, topic_key, revision_count, duplicate_count, last_seen_at, created_at, updated_at, deleted_at
		FROM observations
		WHERE session_id = ? AND id > ? AND deleted_at IS NULL AND archived_at IS NULL AND ifnull(project,'')=?
		ORDER BY id ASC
		LIMIT ?
	`, focus.SessionID, observationID, owner, after)
	if err != nil {
		return nil, fmt.Errorf("timeline: after query: %w", err)
	}
	defer afterRows.Close()

	var afterEntries []TimelineEntry
	for afterRows.Next() {
		var e TimelineEntry
		if err := afterRows.Scan(
			&e.ID, &e.SessionID, &e.Type, &e.MemoryClass, &e.MemoryPath, &e.Abstract, &e.Overview,
			&e.SummaryState, &e.SummaryRevision, &e.StaleAt, &e.StaleReason, &e.Title, &e.Content,
			&e.ToolName, &e.Project, &e.Scope, &e.TopicKey, &e.RevisionCount, &e.DuplicateCount, &e.LastSeenAt,
			&e.CreatedAt, &e.UpdatedAt, &e.DeletedAt,
		); err != nil {
			return nil, err
		}
		afterEntries = append(afterEntries, e)
	}
	if err := afterRows.Err(); err != nil {
		return nil, err
	}

	// 5. Count total observations in the session for context
	var totalInRange int
	s.db.QueryRow(
		"SELECT COUNT(*) FROM observations WHERE session_id = ? AND deleted_at IS NULL AND ifnull(project,'')=? AND (archived_at IS NULL OR id=?)", focus.SessionID, owner, observationID,
	).Scan(&totalInRange)

	return &TimelineResult{
		Focus:        *focus,
		Before:       beforeEntries,
		After:        afterEntries,
		SessionInfo:  session,
		TotalInRange: totalInRange,
	}, nil
}

// normalizeSearchTimeBounds validates and normalizes Since/Until. Both are
// compared against observations.created_at (UTC text). An invalid bound is an
// error, never a silently ignored filter.
func (s *Store) FormatContext(project, scope string) (string, error) {
	var scopeErr error
	scope, scopeErr = NormalizeReadScope(scope)
	if scopeErr != nil {
		return "", scopeErr
	}
	sessions, err := s.RecentSessions(project, 5)
	if err != nil {
		return "", err
	}

	pinned, err := s.PinnedObservations(project, scope)
	if err != nil {
		return "", err
	}

	observations, err := s.recentUnpinnedObservations(project, scope, s.cfg.MaxContextResults)
	if err != nil {
		return "", err
	}

	prompts, err := s.RecentPrompts(project, 10)
	if err != nil {
		return "", err
	}

	if len(sessions) == 0 && len(pinned) == 0 && len(observations) == 0 && len(prompts) == 0 {
		return "", nil
	}

	var b strings.Builder
	b.WriteString("## Memory from Previous Sessions\n\n")

	if len(sessions) > 0 {
		b.WriteString("### Recent Sessions\n")
		for _, sess := range sessions {
			summary := ""
			if sess.Summary != nil {
				summary = fmt.Sprintf(": %s", truncate(*sess.Summary, 200))
			}
			fmt.Fprintf(&b, "- **%s** (project=%s, directory=%s, %s)%s [%d observations]\n",
				sess.ID, sess.Project, sess.Directory, timeutil.FormatLocal(sess.StartedAt), summary, sess.ObservationCount)
		}
		b.WriteString("\n")
	}

	if len(prompts) > 0 {
		b.WriteString("### Recent User Prompts\n")
		for _, p := range prompts {
			fmt.Fprintf(&b, "- %s: %s\n", timeutil.FormatLocal(p.CreatedAt), truncate(p.Content, 200))
		}
		b.WriteString("\n")
	}

	if len(pinned) > 0 {
		b.WriteString("### Pinned\n")
		for _, obs := range pinned {
			fmt.Fprintf(&b, "- [%s] **%s**: %s\n",
				obs.Type, obs.Title, truncate(obs.Content, 300))
		}
		b.WriteString("\n")
	}

	if len(observations) > 0 {
		b.WriteString("### Recent Observations\n")
		for _, obs := range observations {
			fmt.Fprintf(&b, "- [%s] **%s**: %s\n",
				obs.Type, obs.Title, truncate(obs.Content, 300))
		}
		b.WriteString("\n")
	}

	return b.String(), nil
}

// ─── Export / Import ─────────────────────────────────────────────────────────

func parseObservationTime(value string) (time.Time, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return time.Time{}, fmt.Errorf("empty timestamp")
	}
	formats := []string{"2006-01-02 15:04:05", "2006-01-02 15:04:05Z07:00", time.RFC3339, time.RFC3339Nano, "2006-01-02"}
	for _, layout := range formats {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported timestamp %q", value)
}

type observationScanner interface {
	Scan(dest ...any) error
}

func scanObservationRow(scanner observationScanner, o *Observation) error {
	return scanner.Scan(
		&o.ID, &o.SyncID, &o.SessionID, &o.Type, &o.MemoryClass,
		&o.MemoryPath, &o.Abstract, &o.Overview, &o.SummaryState, &o.SummaryRevision, &o.StaleAt, &o.StaleReason,
		&o.Title, &o.Content, &o.ToolName, &o.Project, &o.Scope, &o.TopicKey, &o.RevisionCount, &o.DuplicateCount, &o.LastSeenAt, &o.ReviewAfter,
		&o.RecallCount, &o.LastRecallAt,
		&o.Pinned, &o.CreatedAt, &o.UpdatedAt, &o.DeletedAt, &o.ArchivedAt,
	)
}

func (s *Store) queryObservations(query string, args ...any) ([]Observation, error) {
	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []Observation
	for rows.Next() {
		var o Observation
		if err := scanObservationRow(rows, &o); err != nil {
			return nil, err
		}
		results = append(results, o)
	}
	return results, rows.Err()
}
