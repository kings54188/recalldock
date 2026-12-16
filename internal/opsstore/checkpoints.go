package opsstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"recalldock.local/recalldock/internal/worklog"
)

func (s *Store) Save(root, lane string, expected int64, cp Checkpoint) (Snapshot, error) {
	return s.SaveContext(context.Background(), root, lane, expected, cp)
}

func (s *Store) SaveContext(ctx context.Context, root, lane string, expected int64, cp Checkpoint) (Snapshot, error) {
	return s.save(ctx, root, lane, expected, expected+1, cp)
}

func (s *Store) save(ctx context.Context, root, lane string, expected, generation int64, cp Checkpoint) (snapshot Snapshot, resultErr error) {
	if expected < 0 || generation <= expected {
		return Snapshot{}, ErrGeneration
	}
	if cp.Status == "" {
		cp.Status = "active"
	}
	root, identity, err := canonicalRoot(root)
	if err != nil {
		return Snapshot{}, err
	}
	if err := s.validateCheckpoint(root, lane, cp); err != nil {
		return Snapshot{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return Snapshot{}, err
	}
	var created *workspaceMarker
	commitFailed := false
	defer func() {
		_ = tx.Rollback()
		if commitFailed {
			// A rejected SQLite COMMIT can leave the connection inside its transaction.
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
		if created != nil {
			if err := created.cleanup(conn); err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("workspace marker recovery failed: %w", err))
			}
		}
	}()
	if err := s.validateWriter(tx, root, identity); err != nil {
		return Snapshot{}, err
	}
	workspace, err := s.workspace(tx, root, identity)
	if errors.Is(err, ErrNotFound) && expected == 0 {
		workspace, created, err = s.createWorkspace(tx, root, identity)
	}
	if err != nil {
		return Snapshot{}, err
	}
	var current int64
	err = tx.QueryRow("SELECT generation FROM tasks WHERE workspace=? AND lane=?", workspace, lane).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Snapshot{}, err
	}
	if current != expected {
		return Snapshot{}, &GenerationConflictError{Expected: expected, Current: current}
	}
	snap, err := s.persist(tx, workspace, root, lane, generation, cp)
	if err != nil {
		return Snapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		commitFailed = true
		return Snapshot{}, err
	}
	return snap, nil
}

func (s *Store) persist(tx *sql.Tx, workspace, root, lane string, generation int64, cp Checkpoint) (Snapshot, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	snap := Snapshot{Root: root, Lane: lane, Generation: generation, UpdatedAt: now, Checkpoint: cp, Writer: s.checkpointWriter()}
	if _, err := tx.Exec("INSERT OR IGNORE INTO tasks(workspace,lane,generation,goal,status,updated_at) VALUES(?,?,0,?,?,?)", workspace, lane, cp.Goal, cp.Status, now); err != nil {
		return Snapshot{}, err
	}
	for _, op := range cp.Operations {
		var fingerprint string
		err := tx.QueryRow("SELECT fingerprint FROM operations WHERE workspace=? AND lane=? AND id=?", workspace, lane, op.ID).Scan(&fingerprint)
		if err == nil && fingerprint != op.InputFingerprint {
			return Snapshot{}, ErrOperationConflict
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Snapshot{}, err
		}
		if _, err := tx.Exec(`INSERT INTO operations(workspace,lane,id,fingerprint,status,evidence) VALUES(?,?,?,?,?,?)
		 ON CONFLICT(workspace,lane,id) DO UPDATE SET status=excluded.status,evidence=excluded.evidence`, workspace, lane, op.ID, op.InputFingerprint, op.Status, op.Evidence); err != nil {
			return Snapshot{}, err
		}
	}
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM operations WHERE workspace=? AND lane=? AND status IN ('started','applied','needs_check'))", workspace, lane).Scan(&snap.NeedsCheck); err != nil {
		return Snapshot{}, err
	}
	body, err := json.Marshal(cp)
	if err != nil {
		return Snapshot{}, err
	}
	writer, err := json.Marshal(snap.Writer)
	if err != nil {
		return Snapshot{}, err
	}
	result, err := tx.Exec("INSERT INTO checkpoints(workspace,lane,generation,goal,status,needs_check,body,writer,created_at) VALUES(?,?,?,?,?,?,?,?,?)", workspace, lane, generation, cp.Goal, cp.Status, snap.Task().NeedsCheck, string(body), string(writer), now)
	if err != nil {
		return Snapshot{}, err
	}
	snap.ID, err = result.LastInsertId()
	if err != nil {
		return Snapshot{}, err
	}
	_, err = tx.Exec("UPDATE tasks SET generation=?,checkpoint_id=?,goal=?,status=?,needs_check=?,updated_at=? WHERE workspace=? AND lane=?", generation, snap.ID, cp.Goal, cp.Status, snap.Task().NeedsCheck, now, workspace, lane)
	return snap, err
}

func (s *Store) Append(root, lane string, expected int64, event Event, patch Patch) (Snapshot, error) {
	return s.AppendContext(context.Background(), root, lane, expected, event, patch)
}

func (s *Store) AppendContext(ctx context.Context, root, lane string, expected int64, event Event, patch Patch) (Snapshot, error) {
	if !namePattern.MatchString(lane) {
		return Snapshot{}, ErrInvalidLane
	}
	// An event appends to an existing lane, so it needs a real expected
	// generation. This used to return ErrGeneration, whose message says
	// "generation mismatch; reread before retry" with no expected/current values —
	// so a caller passing expected=0 was told to reread a lane that may not even
	// exist, and would loop. It is an argument error, not a CAS conflict.
	if expected < 1 {
		return Snapshot{}, errors.New("events require expected >= 1: append to an existing lane; use checkpoint with expected=0 to create one")
	}
	if expected == 9223372036854775807 {
		return Snapshot{}, ErrGeneration
	}
	if err := validateEvent(event); err != nil {
		return Snapshot{}, err
	}
	root, identity, err := canonicalRoot(root)
	if err != nil {
		return Snapshot{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Snapshot{}, err
	}
	defer tx.Rollback()
	if err := s.validateWriter(tx, root, identity); err != nil {
		return Snapshot{}, err
	}
	workspace, err := s.workspace(tx, root, identity)
	if err != nil {
		return Snapshot{}, err
	}
	body, _ := json.Marshal(struct {
		Event Event `json:"event"`
		Patch Patch `json:"patch"`
	}{event, patch})
	hash := digest(body)
	var replayGeneration int64
	err = tx.QueryRow("SELECT generation FROM events WHERE workspace=? AND lane=? AND id=? AND digest=?", workspace, lane, event.ID, hash).Scan(&replayGeneration)
	if err == nil {
		snap, err := s.readSnapshot(tx, workspace, root, lane, replayGeneration)
		snap.Replayed = true
		return snap, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Snapshot{}, err
	}
	if _, err := Encode(json.RawMessage(body), "l2", DetailLimit); err != nil {
		return Snapshot{}, err
	}
	snap, err := s.readSnapshot(tx, workspace, root, lane, 0)
	if err != nil {
		return Snapshot{}, err
	}
	if snap.Generation != expected {
		return Snapshot{}, &GenerationConflictError{Expected: expected, Current: snap.Generation}
	}
	cp := snap.Checkpoint
	if patch.Summary != nil {
		cp.Summary = *patch.Summary
	}
	if patch.Next != nil {
		cp.Next = *patch.Next
	}
	if patch.Status != nil {
		cp.Status = *patch.Status
	}
	if patch.Blockers != nil {
		cp.Blockers = *patch.Blockers
	}
	op := worklog.Operation{ID: event.ID, InputFingerprint: event.InputFingerprint, Status: event.Status, Evidence: event.Evidence}
	found := false
	for i := range cp.Operations {
		if cp.Operations[i].ID == op.ID {
			cp.Operations[i] = op
			found = true
			break
		}
	}
	if !found {
		cp.Operations = append(cp.Operations, op)
		if len(cp.Operations) > 12 {
			cp.Operations = cp.Operations[1:]
		}
	}
	if err := s.validateCheckpoint(root, lane, cp); err != nil {
		return Snapshot{}, err
	}
	snap, err = s.persist(tx, workspace, root, lane, expected+1, cp)
	if err != nil {
		return Snapshot{}, err
	}
	if _, err := tx.Exec("INSERT INTO events(workspace,lane,id,digest,generation,body) VALUES(?,?,?,?,?,?)", workspace, lane, event.ID, hash, snap.Generation, string(body)); err != nil {
		return Snapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return Snapshot{}, err
	}
	return snap, nil
}
