package store

import (
	"database/sql"
	"errors"
	"fmt"
	"modernc.org/sqlite"
)

func (s *Store) CreateSession(id, project, directory string) error {
	return s.CreateSessionWithOrigin(id, project, directory, SessionOriginUnknown)
}

// CreateSessionWithOrigin registers a session and records which transport
// created it. The origin is provenance for review, never an authentication
// token: callers must not pass a trusted label they did not obtain from that
// transport.
func (s *Store) CreateSessionWithOrigin(id, project, directory, origin string) error {
	// Normalize and resolve a unique registered name to its project identity.
	// This does not consult the filesystem: deleted projects keep their ID.
	project, _ = NormalizeProject(project)
	canonical, err := s.CanonicalProjectKey(project)
	if err != nil {
		return err
	}
	project = canonical
	origin = NormalizeSessionOrigin(origin)
	if err := s.validateRegisteredWrite(project, directory, origin); err != nil {
		return err
	}
	return s.withTx(func(tx *sql.Tx) error {
		if target, err := projectKeyRetirementTx(tx, project); err != nil {
			return err
		} else if target != "" {
			return ErrRetiredProjectKey
		}
		// Check and write under the same transaction for both registered IDs and
		// legacy keys. A reused ID must never journal a caller's different owner.
		var existingProject, existingDirectory string
		err := tx.QueryRow(`SELECT project,directory FROM sessions WHERE id=?`, id).Scan(&existingProject, &existingDirectory)
		if err == nil {
			strict := isRegisteredProjectID(project)
			if ((strict || existingProject != "" && project != "") && existingProject != project) ||
				((strict || existingDirectory != "" && directory != "") && canonicalDataDir(existingDirectory) != canonicalDataDir(directory)) {
				return ErrSessionScopeMismatch
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := s.createSessionTx(tx, id, project, directory, origin); err != nil {
			return err
		}
		// Idempotent registration does not reopen a completed session. Replicate
		// the actual row, including its end metadata, rather than an active stub.
		payload := syncSessionPayload{ID: id}
		if err := tx.QueryRow(`SELECT project,directory,started_at,ended_at,summary,ifnull(origin,'unknown') FROM sessions WHERE id=?`, id).
			Scan(&payload.Project, &payload.Directory, &payload.StartedAt, &payload.EndedAt, &payload.Summary, &payload.Origin); err != nil {
			return err
		}
		return s.enqueueSyncMutationTx(tx, SyncEntitySession, id, SyncOpUpsert, payload)
	})
}

func (s *Store) EndSession(id string, summary string) error {
	return s.withTx(func(tx *sql.Tx) error {
		// Only end sessions that are still active: repeating mem_session_end
		// must not refresh ended_at or overwrite the stored summary.
		res, err := s.execHook(tx,
			`UPDATE sessions SET ended_at = datetime('now'), summary = ? WHERE id = ? AND ended_at IS NULL`,
			nullableString(summary), id,
		)
		if err != nil {
			return err
		}
		rows, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if rows == 0 {
			var one int
			err := tx.QueryRow(`SELECT 1 FROM sessions WHERE id = ?`, id).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				// Unknown ids must surface as errors: silently reporting success
				// hides host/session lifecycle drift from both callers.
				return ErrSessionNotFound
			}
			return err
		}

		var startedAt, endedAt string
		var project, directory string
		var storedSummary *string
		if err := tx.QueryRow(
			`SELECT project, directory, started_at, ended_at, summary FROM sessions WHERE id = ?`,
			id,
		).Scan(&project, &directory, &startedAt, &endedAt, &storedSummary); err != nil {
			return err
		}

		return s.enqueueSyncMutationTx(tx, SyncEntitySession, id, SyncOpUpsert, syncSessionPayload{
			ID:        id,
			Project:   project,
			Directory: directory,
			StartedAt: startedAt,
			EndedAt:   &endedAt,
			Summary:   storedSummary,
		})
	})
}

// ResumeSession reopens an existing matching host session without creating a
// new identity or retaining an old summary. The caller must verify the actual
// host event and project/root before invoking it.
func (s *Store) ResumeSession(id, project, directory string) error {
	return s.withTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE sessions SET ended_at=NULL, summary=NULL WHERE id=? AND project=? AND directory=?`, id, project, directory)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("session scope mismatch")
		}
		var startedAt string
		if err := tx.QueryRow(`SELECT started_at FROM sessions WHERE id=?`, id).Scan(&startedAt); err != nil {
			return err
		}
		return s.enqueueSyncMutationTx(tx, SyncEntitySession, id, SyncOpUpsert, syncSessionPayload{ID: id, Project: project, Directory: directory, StartedAt: startedAt})
	})
}

func (s *Store) GetSession(id string) (*Session, error) {
	row := s.db.QueryRow(
		`SELECT id, project, directory, started_at, ended_at, summary, ifnull(origin, 'unknown') FROM sessions WHERE id = ?`, id,
	)
	var sess Session
	if err := row.Scan(&sess.ID, &sess.Project, &sess.Directory, &sess.StartedAt, &sess.EndedAt, &sess.Summary, &sess.Origin); err != nil {
		return nil, err
	}
	return &sess, nil
}

// SessionOriginStats counts sessions by recorded transport provenance. It is
// a report about metadata claims, not proof of caller identity.
func (s *Store) SessionOriginStats(project string) (map[string]int, error) {
	project, _ = NormalizeProject(project)
	query := `SELECT ifnull(origin, 'unknown') AS o, COUNT(*) FROM sessions`
	args := []any{}
	if project != "" {
		query += ` WHERE LOWER(project) = ?`
		args = append(args, project)
	}
	query += ` GROUP BY o`
	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{
		SessionOriginHost: 0, SessionOriginOperator: 0, SessionOriginModel: 0, SessionOriginUnknown: 0,
	}
	for rows.Next() {
		var origin string
		var count int
		if err := rows.Scan(&origin, &count); err != nil {
			return nil, err
		}
		out[NormalizeSessionOrigin(origin)] += count
	}
	return out, rows.Err()
}

// MostRecentActiveSession resolves the active (un-ended) session for a project
// from the persisted sessions table. It returns the session ID and ok=true when
// such a session exists, or ok=false when none does.
//
// This is the cross-process resolution that fixes issue #386: the SessionStart
// hook registers a UUID session via the HTTP server (POST /sessions) in one
// process, while mem_save runs in the separate MCP (stdio) process. The two
// share only the SQLite store, so the active session must be read from disk —
// never from in-memory state.
//
// Selection rules:
//   - Scope to the (normalized) project.
//   - Require ended_at IS NULL — ended sessions are never returned, so stale
//     sessions naturally fall out without any explicit clearing step.
//   - Exclude the manual-save fallback sessions (id LIKE 'manual-save%'); those
//     are created by the fallback path itself and must not be resolved as "the
//     active session", which would make resolution circular.
//   - When multiple un-ended sessions exist, pick the MOST RECENT by
//     started_at DESC, with id DESC as a deterministic tie-breaker.
func (s *Store) MostRecentActiveSession(project string) (string, bool, error) {
	project, _ = NormalizeProject(project)
	if project == "" {
		return "", false, nil
	}

	var id string
	err := s.db.QueryRow(`
		SELECT id
		FROM sessions
		WHERE LOWER(project) = ?
		  AND ended_at IS NULL
		  AND id NOT LIKE 'manual-save%'
		ORDER BY datetime(started_at) DESC, id DESC
		LIMIT 1
	`, project).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

func (s *Store) RecentSessions(project string, limit int) ([]SessionSummary, error) {
	// Normalize project filter for case-insensitive matching
	project, _ = NormalizeProject(project)

	if limit <= 0 {
		limit = 5
	}

	query := `
		SELECT s.id, s.project, s.directory, s.started_at, s.ended_at, s.summary,
		       COUNT(o.id) as observation_count
		FROM sessions s
		LEFT JOIN observations o ON o.session_id = s.id AND o.deleted_at IS NULL
		WHERE 1=1
	`
	args := []any{}

	if project != "" {
		query += " AND LOWER(s.project) = ?"
		args = append(args, project)
	}

	query += " GROUP BY s.id ORDER BY MAX(datetime(COALESCE(o.created_at, s.started_at))) DESC, s.id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []SessionSummary
	for rows.Next() {
		var ss SessionSummary
		if err := rows.Scan(&ss.ID, &ss.Project, &ss.Directory, &ss.StartedAt, &ss.EndedAt, &ss.Summary, &ss.ObservationCount); err != nil {
			return nil, err
		}
		results = append(results, ss)
	}
	return results, rows.Err()
}

// AllSessions returns recent sessions ordered by most recent first (for TUI browsing).
func (s *Store) AllSessions(project string, limit int) ([]SessionSummary, error) {
	if limit <= 0 {
		limit = 50
	}

	query := `
		SELECT s.id, s.project, s.started_at, s.ended_at, s.summary,
		       COUNT(o.id) as observation_count
		FROM sessions s
		LEFT JOIN observations o ON o.session_id = s.id AND o.deleted_at IS NULL
		WHERE 1=1
	`
	args := []any{}

	if project != "" {
		query += " AND s.project = ?"
		args = append(args, project)
	}

	query += " GROUP BY s.id ORDER BY MAX(datetime(COALESCE(o.created_at, s.started_at))) DESC, s.id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []SessionSummary
	for rows.Next() {
		var ss SessionSummary
		if err := rows.Scan(&ss.ID, &ss.Project, &ss.StartedAt, &ss.EndedAt, &ss.Summary, &ss.ObservationCount); err != nil {
			return nil, err
		}
		results = append(results, ss)
	}
	return results, rows.Err()
}

// AllObservations returns recent observations ordered by most recent first (for TUI browsing).
func (s *Store) DeleteSession(id string) error {
	return s.withTx(func(tx *sql.Tx) error {
		var project string
		if err := tx.QueryRow(`SELECT project FROM sessions WHERE id = ?`, id).Scan(&project); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: %q", ErrSessionNotFound, id)
			}
			return fmt.Errorf("delete session: load session: %w", err)
		}

		var enrolled int
		if err := tx.QueryRow(`SELECT 1 FROM sync_enrolled_projects WHERE project = ? LIMIT 1`, project).Scan(&enrolled); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("delete session: check enrollment: %w", err)
			}
		}
		// Count ALL observations for the session, including soft-deleted ones,
		// because the FK constraint on observations.session_id has no ON DELETE CASCADE.
		var count int
		rows, err := s.queryItHook(tx, `SELECT COUNT(*) FROM observations WHERE session_id = ?`, id)
		if err != nil {
			return fmt.Errorf("delete session: count observations: %w", err)
		}
		if rows.Next() {
			if err := rows.Scan(&count); err != nil {
				_ = rows.Close()
				return fmt.Errorf("delete session: count observations: %w", err)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("delete session: count observations: %w", err)
		}
		_ = rows.Close()
		if count > 0 {
			return fmt.Errorf("%w: session %q has %d observation(s), including soft-deleted rows; no automatic cascade performed", ErrSessionHasObservations, id, count)
		}

		if err := validateSessionPromptOwnersTx(tx, project, id); err != nil {
			return err
		}
		promptRows, err := tx.Query(`SELECT id FROM user_prompts WHERE session_id=?`, id)
		if err != nil {
			return err
		}
		defer func() { _ = promptRows.Close() }()
		var promptIDs []int64
		for promptRows.Next() {
			var promptID int64
			if err := promptRows.Scan(&promptID); err != nil {
				return closeRowsWithError(promptRows, err)
			}
			promptIDs = append(promptIDs, promptID)
		}
		if err := promptRows.Err(); err != nil {
			return closeRowsWithError(promptRows, err)
		}
		if err := promptRows.Close(); err != nil {
			return err
		}
		for _, promptID := range promptIDs {
			if err := s.deletePromptTx(tx, promptID); err != nil {
				return err
			}
		}

		res, err := s.execHook(tx, `DELETE FROM sessions WHERE id = ?`, id)
		if err != nil {
			var sqliteErr *sqlite.Error
			if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqliteConstraintForeignKey {
				return fmt.Errorf("%w: session %q has observation(s), including soft-deleted rows; no automatic cascade performed", ErrSessionHasObservations, id)
			}
			return fmt.Errorf("delete session: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("delete session: rows affected: %w", err)
		}
		if n == 0 {
			return fmt.Errorf("%w: %q", ErrSessionNotFound, id)
		}

		if enrolled == 1 {
			now := Now()
			if err := s.enqueueSyncMutationTx(tx, SyncEntitySession, id, SyncOpDelete, syncSessionPayload{
				ID:        id,
				Project:   project,
				DeletedAt: &now,
			}); err != nil {
				return fmt.Errorf("delete session: enqueue mutation: %w", err)
			}
		}

		return nil
	})
}

// ─── Delete Prompt ───────────────────────────────────────────────────────────

// DeletePrompt hard-deletes a single prompt by ID and records a sync tombstone.
// It returns ErrPromptNotFound if no prompt with that ID exists.
func (s *Store) createSessionTx(tx *sql.Tx, id, project, directory, origin string) error {
	origin = NormalizeSessionOrigin(origin)
	_, err := s.execHook(tx,
		`INSERT INTO sessions (id, project, directory, origin) VALUES (?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   project   = CASE WHEN sessions.project = '' THEN excluded.project ELSE sessions.project END,
		   directory = CASE WHEN sessions.directory = '' THEN excluded.directory ELSE sessions.directory END,
		   origin    = CASE
		                 WHEN ifnull(sessions.origin, '') IN ('', 'unknown') THEN excluded.origin
		                 WHEN ifnull(excluded.origin, '') = 'host' THEN 'host'
		                 WHEN ifnull(excluded.origin, '') = 'operator' AND ifnull(sessions.origin, '') = 'model' THEN 'operator'
		                 ELSE ifnull(sessions.origin, 'unknown')
		               END`,
		id, project, directory, origin,
	)
	return err
}
