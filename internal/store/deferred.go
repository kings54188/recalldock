package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
)

type ReplayDeferredResult struct {
	Retried   int
	Succeeded int
	Failed    int
	Dead      int
}

// ReplayDeferred retries all rows in sync_apply_deferred with apply_status='deferred'
// (up to 50 per call, ordered by first_seen_at). For each row:
//   - Calls applyPulledMutationTx inside a transaction.
//   - On success: the apply itself deletes the deferred row (applyRelationUpsertTx
//     already includes DELETE FROM sync_apply_deferred on success path).
//   - On ErrRelationFKMissing: increments retry_count; if retry_count reaches 5,
//     marks apply_status='dead'. Otherwise updates last_error + last_attempted_at.
//   - On ErrApplyDead or other decode errors: marks apply_status='dead'.
//
// Dead rows are never retried. Idempotent: calling twice in one cycle does not
// double-retry because successful rows are deleted and failed rows update retry_count
// in place.
//
// Returns counts (retried, succeeded, failed, dead) for caller logging.
func (s *Store) ReplayDeferred() (result ReplayDeferredResult, err error) {
	const limit = 50
	const deadThreshold = 5

	rows, err := s.db.Query(`
		SELECT sync_id, entity, payload, retry_count
		FROM sync_apply_deferred
		WHERE apply_status = 'deferred'
		ORDER BY first_seen_at
		LIMIT ?
	`, limit)
	if err != nil {
		return result, fmt.Errorf("ReplayDeferred: list deferred: %w", err)
	}

	type deferredRow struct {
		syncID     string
		entity     string
		payload    string
		retryCount int
	}

	var pending []deferredRow
	for rows.Next() {
		var r deferredRow
		if err := rows.Scan(&r.syncID, &r.entity, &r.payload, &r.retryCount); err != nil {
			rows.Close()
			return result, fmt.Errorf("ReplayDeferred: scan: %w", err)
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return result, fmt.Errorf("ReplayDeferred: rows error: %w", err)
	}

	for _, row := range pending {
		result.Retried++
		var envelope struct {
			Project string `json:"project"`
		}
		_ = decodeSyncPayload([]byte(row.payload), &envelope)
		mut := SyncMutation{
			Entity:    row.entity,
			EntityKey: row.syncID,
			Op:        SyncOpUpsert,
			Payload:   row.payload,
			Source:    SyncSourceRemote,
			Project:   envelope.Project,
		}

		applyErr := s.withTx(func(tx *sql.Tx) error {
			return s.applyPulledMutationTx(tx, mut)
		})

		if applyErr == nil {
			// Success: applyRelationUpsertTx already deleted the deferred row.
			result.Succeeded++
			log.Printf("[store] replayDeferred: applied sync_id=%s", row.syncID)
			continue
		}

		// Classify the error and update the deferred row.
		newRetry := row.retryCount + 1
		var newStatus string
		if isTransientDeferredApplyError(applyErr) && newRetry < deadThreshold {
			// Still retryable.
			newStatus = "deferred"
			result.Failed++
		} else {
			// Dead: either retry cap reached or non-retryable error.
			newStatus = "dead"
			result.Dead++
			log.Printf("[store] replayDeferred: marking dead sync_id=%s retry_count=%d err=%v",
				row.syncID, newRetry, applyErr)
		}

		if _, uErr := s.db.Exec(`
			UPDATE sync_apply_deferred
			SET retry_count = ?, apply_status = ?, last_error = ?, last_attempted_at = datetime('now')
			WHERE sync_id = ?
		`, newRetry, newStatus, applyErr.Error(), row.syncID); uErr != nil {
			log.Printf("[store] replayDeferred: update row sync_id=%s: %v", row.syncID, uErr)
		}
	}

	return result, nil
}

// CountDeferredAndDead returns the count of rows in sync_apply_deferred grouped
// by apply_status. Only 'deferred' and 'dead' statuses are counted; 'applied'
// rows (if any) are not included.
func (s *Store) CountDeferredAndDead() (deferred, dead int, err error) {
	rows, err := s.db.Query(`
		SELECT apply_status, count(*)
		FROM sync_apply_deferred
		WHERE apply_status IN ('deferred', 'dead')
		GROUP BY apply_status
	`)
	if err != nil {
		return 0, 0, fmt.Errorf("CountDeferredAndDead: query: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return 0, 0, fmt.Errorf("CountDeferredAndDead: scan: %w", err)
		}
		switch status {
		case "deferred":
			deferred = n
		case "dead":
			dead = n
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("CountDeferredAndDead: rows error: %w", err)
	}
	return deferred, dead, nil
}

// ─── Phase 3: ListDeferred / GetDeferred ─────────────────────────────────────

// ListDeferred returns rows from sync_apply_deferred with optional status filter
// and pagination. The payload field is decoded to map[string]any; on malformed
// JSON, PayloadValid is false and PayloadRaw is preserved.
func (s *Store) ListDeferred(opts ListDeferredOptions) ([]DeferredRow, error) {
	query := `
		SELECT sync_id, entity, payload, apply_status, retry_count,
		       last_error, last_attempted_at, first_seen_at
		FROM sync_apply_deferred
		WHERE 1=1`
	var args []any

	if opts.Status != "" {
		query += ` AND apply_status = ?`
		args = append(args, opts.Status)
	}
	query += ` ORDER BY first_seen_at`
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	} else if opts.Offset > 0 {
		query += ` LIMIT -1`
	}
	if opts.Offset > 0 {
		query += ` OFFSET ?`
		args = append(args, opts.Offset)
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("ListDeferred: query: %w", err)
	}
	defer rows.Close()

	var result []DeferredRow
	for rows.Next() {
		row, err := scanDeferredRow(rows)
		if err != nil {
			return nil, fmt.Errorf("ListDeferred: scan: %w", err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ListDeferred: rows error: %w", err)
	}
	if result == nil {
		result = []DeferredRow{}
	}
	return result, nil
}

// GetDeferred returns a single row from sync_apply_deferred by sync_id.
// Returns an error wrapping "not found" when no row exists (matches FindCandidates style).
func (s *Store) GetDeferred(syncID string) (DeferredRow, error) {
	row := s.db.QueryRow(`
		SELECT sync_id, entity, payload, apply_status, retry_count,
		       last_error, last_attempted_at, first_seen_at
		FROM sync_apply_deferred
		WHERE sync_id = ?
	`, syncID)
	result, err := scanDeferredRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return DeferredRow{}, fmt.Errorf("GetDeferred: deferred row %q not found", syncID)
	}
	if err != nil {
		return DeferredRow{}, fmt.Errorf("GetDeferred: %w", err)
	}
	return result, nil
}

// scannable is a common interface for *sql.Row and *sql.Rows.Scan.
type scannable interface {
	Scan(dest ...any) error
}

// scanDeferredRow scans a single sync_apply_deferred row into a DeferredRow.
// The payload is decoded to map[string]any; malformed JSON sets PayloadValid=false.
func scanDeferredRow(row scannable) (DeferredRow, error) {
	var r DeferredRow
	var rawPayload string
	if err := row.Scan(
		&r.SyncID, &r.Entity, &rawPayload, &r.ApplyStatus, &r.RetryCount,
		&r.LastError, &r.LastAttemptedAt, &r.FirstSeenAt,
	); err != nil {
		return r, err
	}
	r.PayloadRaw = rawPayload
	var decoded map[string]any
	if err := json.Unmarshal([]byte(rawPayload), &decoded); err == nil {
		r.Payload = decoded
		r.PayloadValid = true
	} else {
		r.PayloadValid = false
	}
	return r, nil
}

// ListObservationSyncPayloads returns the decoded payloads of all sync_mutations
// rows whose entity = 'observation'. Used by integration tests to assert that
// new observation columns (review_after, expires_at, embedding*) are NOT present
// in the sync wire format in Phase 1 (REQ-009).
func (s *Store) ListObservationSyncPayloads() ([]any, error) {
	rows, err := s.db.Query(`
		SELECT payload
		FROM sync_mutations
		WHERE entity = 'observation'
		ORDER BY seq ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("ListObservationSyncPayloads: query: %w", err)
	}
	defer rows.Close()

	var payloads []any
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("ListObservationSyncPayloads: scan: %w", err)
		}
		var p syncObservationPayload
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, fmt.Errorf("ListObservationSyncPayloads: unmarshal: %w", err)
		}
		payloads = append(payloads, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ListObservationSyncPayloads: rows error: %w", err)
	}
	return payloads, nil
}

// directoryMissing is intentionally narrow: only a definitely absent root
// bypasses the historical-candidate binding check. Permission errors, symlink
// tricks or an existing but unbound root still fail closed elsewhere.
func directoryMissing(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Lstat(path)
	return os.IsNotExist(err)
}
