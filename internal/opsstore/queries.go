package opsstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

func (s *Store) readSnapshot(q queryer, workspace, root, lane string, generation int64) (Snapshot, error) {
	var body string
	var writer sql.NullString
	snap := Snapshot{Root: root, Lane: lane}
	err := q.QueryRow(`SELECT c.id,c.generation,c.body,c.created_at,`+s.writerSQL("c")+`,
	CASE WHEN ?=0 THEN EXISTS(SELECT 1 FROM operations o WHERE o.workspace=c.workspace AND o.lane=c.lane AND o.status IN ('started','applied','needs_check')) ELSE c.needs_check END FROM checkpoints c
	WHERE c.workspace=? AND c.lane=? AND c.generation=CASE WHEN ?=0 THEN
	(SELECT generation FROM tasks WHERE workspace=? AND lane=?) ELSE ? END`, generation, workspace, lane, generation, workspace, lane, generation).Scan(&snap.ID, &snap.Generation, &body, &snap.UpdatedAt, &writer, &snap.NeedsCheck)
	if errors.Is(err, sql.ErrNoRows) {
		return Snapshot{}, ErrNotFound
	}
	if err != nil {
		return Snapshot{}, err
	}
	if err := json.Unmarshal([]byte(body), &snap.Checkpoint); err != nil {
		return Snapshot{}, err
	}
	snap.Writer, err = decodeWriter(writer)
	return snap, err
}

func (s *Store) Read(root, lane string, generation int64) (Snapshot, error) {
	return s.ReadContext(context.Background(), root, lane, generation)
}

func (s *Store) ReadContext(ctx context.Context, root, lane string, generation int64) (Snapshot, error) {
	return s.ReadWithOptions(ctx, root, lane, generation, ReadOptions{})
}

// ReadWithOptions reads the selected task checkpoint and, when reading the
// latest generation (0), falls back to or attaches a newer deterministic
// safety-net snapshot while honoring opts.ExcludeSlotKey.
func (s *Store) ReadWithOptions(ctx context.Context, root, lane string, generation int64, opts ReadOptions) (Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !namePattern.MatchString(lane) {
		return Snapshot{}, ErrInvalidLane
	}
	if generation < 0 {
		return Snapshot{}, errors.New("generation must be 0 (latest) or a positive generation")
	}
	root, identity, err := canonicalRoot(root)
	if err != nil {
		return Snapshot{}, err
	}
	excludeSlotKey := strings.TrimSpace(opts.ExcludeSlotKey)
	q := contextQueryer{ctx, s.db}
	workspace, err := s.workspace(q, root, identity)
	if errors.Is(err, ErrNotFound) && generation == 0 {
		ds, dsErr := s.queryDeterministicSnapshot(q, "", root, lane, excludeSlotKey)
		if dsErr != nil {
			return Snapshot{}, dsErr
		}
		if ds != nil {
			return snapshotFromDeterministic(root, lane, ds), nil
		}
		return Snapshot{}, ErrNotFound
	}
	if err != nil {
		return Snapshot{}, err
	}
	snap, err := s.readSnapshot(q, workspace, root, lane, generation)
	if generation != 0 {
		return snap, err
	}
	if errors.Is(err, ErrNotFound) {
		ds, dsErr := s.queryDeterministicSnapshot(q, workspace, root, lane, excludeSlotKey)
		if dsErr != nil {
			return Snapshot{}, dsErr
		}
		if ds != nil {
			return snapshotFromDeterministic(root, lane, ds), nil
		}
		return Snapshot{}, ErrNotFound
	}
	if err != nil {
		return Snapshot{}, err
	}
	// Formal checkpoint exists: if a deterministic safety-net snapshot is newer
	// than the formal checkpoint (formal checkpoint is stale), attach it without
	// mutating or overwriting the formal checkpoint fields.
	if ds, dsErr := s.queryDeterministicSnapshot(q, workspace, root, lane, excludeSlotKey); dsErr == nil && ds != nil {
		if isTimestampNewer(ds.CapturedAt, snap.UpdatedAt) {
			clone := *ds
			clone.StaleFormal = true
			snap.DeterministicSnapshot = &clone
		}
	}
	return snap, nil
}

func pageLimit(n int) int {
	if n <= 0 || n > 20 {
		return 5
	}
	return n
}

func ValidateFindOptions(opts FindOptions) error {
	if !safeText(opts.Query, 200) || opts.Limit < 0 || opts.Limit > 20 {
		return errors.New("invalid bounded task query or limit; limit must be 1..20")
	}
	switch opts.Status {
	case "", "active", "blocked", "completed", "archived", "all":
	default:
		return errors.New("status must be active, blocked, completed, archived or all")
	}
	switch opts.Order {
	case "", "recent":
		if opts.After != "" {
			id, err := strconv.ParseInt(strings.TrimPrefix(opts.After, "recent:"), 10, 64)
			if !strings.HasPrefix(opts.After, "recent:") || err != nil || id < 1 {
				return errors.New("invalid recent cursor; reuse work_find after with order=recent")
			}
		}
	case "lane":
		if opts.After != "" && !namePattern.MatchString(opts.After) {
			return errors.New("invalid lane cursor; reuse work_find after with order=lane")
		}
	default:
		return errors.New("order must be recent or lane")
	}
	return nil
}

func (s *Store) Find(root string, opts FindOptions) (TaskPage, error) {
	page := TaskPage{Tasks: []Task{}, Order: opts.Order}
	if page.Order == "" {
		page.Order = "recent"
	}
	if err := ValidateFindOptions(opts); err != nil {
		return page, err
	}
	root, identity, err := canonicalRoot(root)
	if err != nil {
		return page, err
	}
	workspace, err := s.workspace(s.db, root, identity)
	if errors.Is(err, ErrNotFound) {
		return page, nil
	}
	if err != nil {
		return page, err
	}
	order, boundary := "checkpoint_id DESC", "(?=0 OR checkpoint_id<?)"
	var cursor any = int64(0)
	if page.Order == "lane" {
		order, boundary, cursor = "lane", "lane>?", opts.After
	} else if opts.After != "" {
		cursor, _ = strconv.ParseInt(strings.TrimPrefix(opts.After, "recent:"), 10, 64)
	}
	cursorArgs := []any{cursor}
	if page.Order == "recent" {
		cursorArgs = append(cursorArgs, cursor)
	}
	query := `WITH needle AS (SELECT lower(?) AS value), matched AS (
	 SELECT t.checkpoint_id,t.lane,t.generation,t.goal,t.status,
	 EXISTS(SELECT 1 FROM operations o WHERE o.workspace=t.workspace AND o.lane=t.lane AND o.status IN ('started','applied','needs_check')) AS needs_check,t.updated_at,` + s.writerSQL("c") + ` AS writer
	 FROM tasks t JOIN checkpoints c ON c.id=t.checkpoint_id CROSS JOIN needle
	 WHERE t.workspace=? AND ((?='' AND t.status<>'archived') OR ?='all' OR t.status=?)
	 AND (needle.value='' OR instr(lower(t.goal || char(10) || t.lane || char(10) ||
	 coalesce(json_extract(c.body,'$.summary'),'') || char(10) || coalesce(json_extract(c.body,'$.details'),'') || char(10) ||
	 coalesce(json_extract(c.body,'$.next'),'') || char(10) || coalesce(json_extract(c.body,'$.blockers'),'')),needle.value)>0
	 OR EXISTS (SELECT 1 FROM events e WHERE e.workspace=t.workspace AND e.lane=t.lane AND
	 instr(lower(coalesce(json_extract(e.body,'$.event.summary'),'') || char(10) ||
	 coalesce(json_extract(e.body,'$.event.details'),'')),needle.value)>0))),
	 selected AS (SELECT * FROM matched WHERE ` + boundary + ` ORDER BY ` + order + ` LIMIT ?)
	 SELECT selected.*,total FROM (SELECT count(*) AS total FROM matched) LEFT JOIN selected ON 1=1
	 ORDER BY ` + order
	args := []any{opts.Query, workspace, opts.Status, opts.Status, opts.Status}
	args = append(args, cursorArgs...)
	args = append(args, pageLimit(opts.Limit)+1)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	page, err = scanTaskPage(rows, root, page)
	if err != nil {
		return page, err
	}
	if len(page.Tasks) > pageLimit(opts.Limit) {
		page.Tasks = page.Tasks[:pageLimit(opts.Limit)]
		page.HasMore = true
		page.After = taskCursor(page.Tasks[len(page.Tasks)-1], page.Order)
	}
	return page, nil
}

func taskCursor(task Task, order string) string {
	if order == "lane" {
		return task.Lane
	}
	return "recent:" + strconv.FormatInt(task.ID, 10)
}

func (s *Store) History(root, lane string, before int64, limit int) (TaskPage, error) {
	page := TaskPage{Tasks: []Task{}}
	if !namePattern.MatchString(lane) {
		return page, ErrInvalidLane
	}
	if before < 0 {
		return page, errors.New("before must be 0 (latest) or a positive generation")
	}
	if limit < 0 || limit > 20 {
		return page, errors.New("limit must be 1..20")
	}
	root, identity, err := canonicalRoot(root)
	if err != nil {
		return page, err
	}
	workspace, err := s.workspace(s.db, root, identity)
	if errors.Is(err, ErrNotFound) {
		if snaps, snapErr := s.listRecentDeterministicSnapshots(context.Background(), "", root, maxHistoryDeterministicSnapshots); snapErr == nil && len(snaps) > 0 {
			page.DeterministicSnapshots = snaps
			return page, nil
		}
		return page, ErrNotFound
	}
	if err != nil {
		return page, err
	}
	rows, err := s.db.Query(`WITH matched AS (
	 SELECT id AS checkpoint_id,lane,generation,goal,status,needs_check,created_at AS updated_at,`+s.writerSQL("")+` AS writer,
	  EXISTS(SELECT 1 FROM events e WHERE e.workspace=checkpoints.workspace AND e.lane=checkpoints.lane AND e.generation=checkpoints.generation) AS has_event
	 FROM checkpoints
	 WHERE workspace=? AND lane=?), selected AS (
	 SELECT * FROM matched WHERE (?=0 OR generation<?) ORDER BY generation DESC LIMIT ?)
	 SELECT selected.*,total FROM (SELECT count(*) AS total FROM matched) LEFT JOIN selected ON 1=1 ORDER BY generation DESC`, workspace, lane, before, before, pageLimit(limit)+1)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	page, err = scanHistoryPage(rows, root, page)
	if err != nil {
		return page, err
	}
	snaps, snapErr := s.listRecentDeterministicSnapshots(context.Background(), workspace, root, maxHistoryDeterministicSnapshots)
	if page.Total == 0 {
		if snapErr == nil && len(snaps) > 0 {
			page.DeterministicSnapshots = snaps
			return page, nil
		}
		return page, ErrNotFound
	}
	if len(page.Tasks) > pageLimit(limit) {
		page.Tasks = page.Tasks[:pageLimit(limit)]
		page.HasMore = true
		page.Before = page.Tasks[len(page.Tasks)-1].Generation
	}
	if snapErr == nil && len(snaps) > 0 {
		page.DeterministicSnapshots = snaps
	}
	return page, nil
}

func scanTaskPage(rows *sql.Rows, root string, page TaskPage) (TaskPage, error) {
	for rows.Next() {
		var id, generation sql.NullInt64
		var lane, goal, status, updatedAt, writerBody sql.NullString
		var needsCheck sql.NullBool
		if err := rows.Scan(&id, &lane, &generation, &goal, &status, &needsCheck, &updatedAt, &writerBody, &page.Total); err != nil {
			return page, err
		}
		if id.Valid {
			writer, err := decodeWriter(writerBody)
			if err != nil {
				return page, err
			}
			page.Tasks = append(page.Tasks, Task{Root: root, ID: id.Int64, Lane: lane.String, Generation: generation.Int64, Goal: clip(goal.String, 200), Status: status.String, NeedsCheck: needsCheck.Bool, UpdatedAt: updatedAt.String, Writer: writer})
		}
	}
	return page, rows.Err()
}

// scanHistoryPage reads a History page, which carries the extra has_event
// column. It is separate from scanTaskPage because Find has no events join and
// the two column sets must stay aligned.
func scanHistoryPage(rows *sql.Rows, root string, page TaskPage) (TaskPage, error) {
	for rows.Next() {
		var id, generation sql.NullInt64
		var lane, goal, status, updatedAt, writerBody sql.NullString
		var needsCheck, hasEvent sql.NullBool
		if err := rows.Scan(&id, &lane, &generation, &goal, &status, &needsCheck, &updatedAt, &writerBody, &hasEvent, &page.Total); err != nil {
			return page, err
		}
		if id.Valid {
			writer, err := decodeWriter(writerBody)
			if err != nil {
				return page, err
			}
			page.Tasks = append(page.Tasks, Task{Root: root, ID: id.Int64, Lane: lane.String, Generation: generation.Int64, Goal: clip(goal.String, 200), Status: status.String, NeedsCheck: needsCheck.Bool, HasEvent: hasEvent.Bool, UpdatedAt: updatedAt.String, Writer: writer})
		}
	}
	return page, rows.Err()
}

func (s *Store) Event(root, lane string, generation int64) (json.RawMessage, error) {
	snap, err := s.Read(root, lane, generation)
	if err != nil {
		return nil, err
	}
	var body string
	err = s.db.QueryRow(`SELECT e.body FROM events e JOIN workspaces w ON w.id=e.workspace WHERE w.root=? AND e.lane=? AND e.generation=?`, snap.Root, lane, snap.Generation).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		// The generation exists (Read succeeded) but carries no event. Reporting
		// ErrNotFound here told a caller its lane was wrong when the lane was
		// fine, which is what drove blind generation probing.
		return nil, ErrNoEventAtGeneration
	}
	return json.RawMessage(body), err
}
