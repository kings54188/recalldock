package opsstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"recalldock.local/recalldock/internal/memorypolicy"
	"recalldock.local/recalldock/internal/worklog"
)

// KindDeterministicSnapshot identifies zero-token safety-net snapshots stored
// separately from formal human/agent checkpoints.
const KindDeterministicSnapshot = "deterministic_snapshot"

// deterministicSnapshotsDDL intentionally omits a foreign key to workspaces(id)
// so background automatic snapshots (NoCreateRootMarker: true) can persist by
// canonical root without ever creating <cwd>/.recalldock/ops-root.json.
const deterministicSnapshotsDDL = `
CREATE TABLE IF NOT EXISTS deterministic_snapshots (
 workspace TEXT NOT NULL,
 slot_key TEXT NOT NULL,
 kind TEXT NOT NULL DEFAULT 'deterministic_snapshot',
 root TEXT NOT NULL DEFAULT '',
 lane TEXT NOT NULL DEFAULT '',
 host TEXT NOT NULL DEFAULT '',
 host_session_id TEXT NOT NULL DEFAULT '',
 session_path TEXT NOT NULL DEFAULT '',
 goal TEXT NOT NULL DEFAULT '',
 summary TEXT NOT NULL DEFAULT '',
 card TEXT NOT NULL,
 char_count INTEGER NOT NULL DEFAULT 0,
 truncated INTEGER NOT NULL DEFAULT 0,
 redacted_count INTEGER NOT NULL DEFAULT 0,
 anomaly_score REAL NOT NULL DEFAULT 0,
 trigger_reason TEXT NOT NULL DEFAULT '',
 section_status TEXT NOT NULL DEFAULT '{}',
 captured_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 PRIMARY KEY(workspace, slot_key)
);`

// DeterministicSaveOptions controls persistence behavior for safety-net snapshots.
type DeterministicSaveOptions struct {
	// NoCreateRootMarker prevents creating <cwd>/.recalldock/ops-root.json when
	// the target directory has not yet been initialized as a formal RecallDock
	// workspace. Required for zero-pollution background auto-snapshots.
	NoCreateRootMarker bool
}

// ReadOptions controls optional filtering when reading checkpoints and
// deterministic safety-net snapshots.
type ReadOptions struct {
	// ExcludeSlotKey skips the caller's own active session slot
	// (e.g. "session:<host>:<session_id>") on unscoped deterministic_snapshot
	// lookups so a newly started session never shadows the prior session's
	// rescue snapshot or triggers a false stale_formal_checkpoint warning.
	ExcludeSlotKey string
}

// DeterministicSnapshotSummary is a compact metadata record surfaced alongside
// work history so operators and agents can inspect recent cross-session
// safety-net snapshots without loading full cards.
type DeterministicSnapshotSummary struct {
	SlotKey       string  `json:"slot_key"`
	Host          string  `json:"host,omitempty"`
	TriggerReason string  `json:"trigger_reason,omitempty"`
	AnomalyScore  float64 `json:"anomaly_score,omitempty"`
	CharCount     int     `json:"char_count"`
	CapturedAt    string  `json:"captured_at"`
}

const maxHistoryDeterministicSnapshots = 5

// DeterministicSnapshot is a single-slot safety-net record captured outside of
// the formal generation-CAS checkpoint stream.
type DeterministicSnapshot struct {
	Kind          string            `json:"kind"`
	SlotKey       string            `json:"slot_key,omitempty"`
	Root          string            `json:"root,omitempty"`
	Lane          string            `json:"lane,omitempty"`
	Host          string            `json:"host,omitempty"`
	HostSessionID string            `json:"host_session_id,omitempty"`
	SessionPath   string            `json:"session_path,omitempty"`
	Goal          string            `json:"goal,omitempty"`
	Summary       string            `json:"summary,omitempty"`
	Card          string            `json:"card"`
	CharCount     int               `json:"char_count"`
	Truncated     bool              `json:"truncated,omitempty"`
	RedactedCount int               `json:"redacted_count,omitempty"`
	AnomalyScore  float64           `json:"anomaly_score,omitempty"`
	TriggerReason string            `json:"trigger_reason,omitempty"`
	SectionStatus map[string]string `json:"section_status,omitempty"`
	CapturedAt    string            `json:"captured_at"`
	UpdatedAt     string            `json:"updated_at"`
	StaleFormal   bool              `json:"stale_formal_checkpoint,omitempty"`
	MissingFormal bool              `json:"missing_formal_checkpoint,omitempty"`
}

// DeterministicSnapshotHint is a compact L1 representation that fits within the
// 2 KiB L1 budget when alerting callers to a newer or fallback safety-net card.
type DeterministicSnapshotHint struct {
	Kind          string  `json:"kind"`
	Host          string  `json:"host,omitempty"`
	HostSessionID string  `json:"host_session_id,omitempty"`
	CapturedAt    string  `json:"captured_at"`
	CharCount     int     `json:"char_count"`
	AnomalyScore  float64 `json:"anomaly_score,omitempty"`
	TriggerReason string  `json:"trigger_reason,omitempty"`
	Summary       string  `json:"summary,omitempty"`
	StaleFormal   bool    `json:"stale_formal_checkpoint,omitempty"`
	MissingFormal bool    `json:"missing_formal_checkpoint,omitempty"`
	Hint          string  `json:"hint"`
}

func (d *DeterministicSnapshot) L1Hint() *DeterministicSnapshotHint {
	if d == nil {
		return nil
	}
	hint := "read mode=l2 to view the full deterministic_snapshot card"
	if d.StaleFormal {
		hint = "formal checkpoint is older than deterministic_snapshot; read mode=l2 for full safety-net card"
	} else if d.MissingFormal {
		hint = "no formal checkpoint saved yet; showing deterministic_snapshot safety net (read mode=l2 for full card)"
	}
	return &DeterministicSnapshotHint{
		Kind:          KindDeterministicSnapshot,
		Host:          d.Host,
		HostSessionID: d.HostSessionID,
		CapturedAt:    d.CapturedAt,
		CharCount:     d.CharCount,
		AnomalyScore:  d.AnomalyScore,
		TriggerReason: d.TriggerReason,
		Summary:       clip(d.Summary, 240),
		StaleFormal:   d.StaleFormal,
		MissingFormal: d.MissingFormal,
		Hint:          hint,
	}
}

// SaveDeterministicSnapshot atomically upserts a single-slot safety-net record
// for (workspace, slot_key) in operations.db. It NEVER touches or overwrites
// formal tasks or checkpoints.
func (s *Store) SaveDeterministicSnapshot(ctx context.Context, root string, rec DeterministicSnapshot) (DeterministicSnapshot, error) {
	return s.SaveDeterministicSnapshotWithOptions(ctx, root, rec, DeterministicSaveOptions{})
}

// SaveDeterministicSnapshotWithOptions upserts a single-slot safety-net record
// with explicit control over workspace root marker creation.
func (s *Store) SaveDeterministicSnapshotWithOptions(ctx context.Context, root string, rec DeterministicSnapshot, opts DeterministicSaveOptions) (DeterministicSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if rec.Lane != "" && !namePattern.MatchString(rec.Lane) {
		return DeterministicSnapshot{}, ErrInvalidLane
	}
	if strings.TrimSpace(rec.Card) == "" {
		return DeterministicSnapshot{}, errors.New("deterministic snapshot card must not be empty")
	}
	if !utf8.ValidString(rec.Card) || memorypolicy.ContainsSecret(rec.Card) {
		return DeterministicSnapshot{}, errors.New("deterministic snapshot card rejected: invalid UTF-8 or unredacted secret")
	}
	if len(rec.Card) > DetailLimit {
		return DeterministicSnapshot{}, ErrBudget
	}

	canonical, identity, err := canonicalRoot(root)
	if err != nil {
		return DeterministicSnapshot{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	rec.Kind = KindDeterministicSnapshot
	rec.Root = canonical
	if strings.TrimSpace(rec.CapturedAt) == "" {
		rec.CapturedAt = now
	}
	rec.UpdatedAt = now
	if rec.CharCount <= 0 {
		rec.CharCount = utf8.RuneCountInString(rec.Card)
	}
	if strings.TrimSpace(rec.SlotKey) == "" {
		rec.SlotKey = defaultDeterministicSlotKey(rec.Lane, rec.Host, rec.HostSessionID)
	}
	if len(rec.SlotKey) > 160 {
		rec.SlotKey = rec.SlotKey[:160]
	}
	rec.Goal = clip(strings.ReplaceAll(strings.ReplaceAll(rec.Goal, "\r", " "), "\n", " "), 240)
	rec.Summary = clip(strings.ReplaceAll(strings.ReplaceAll(rec.Summary, "\r", " "), "\n", " "), 400)
	rec.TriggerReason = clip(strings.TrimSpace(rec.TriggerReason), 64)

	statusJSON := "{}"
	if len(rec.SectionStatus) > 0 {
		if b, mErr := json.Marshal(rec.SectionStatus); mErr == nil {
			statusJSON = string(b)
		}
	}

	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return DeterministicSnapshot{}, err
	}
	defer conn.Close()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return DeterministicSnapshot{}, err
	}
	var created *workspaceMarker
	commitFailed := false
	defer func() {
		_ = tx.Rollback()
		if commitFailed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
		if created != nil {
			_ = created.cleanup(conn)
		}
	}()

	workspace, err := s.workspace(tx, canonical, identity)
	if errors.Is(err, ErrNotFound) {
		if opts.NoCreateRootMarker {
			// Zero-pollution mode: persist under deterministic canonical-root key
			// without touching <cwd>/.recalldock/ops-root.json.
			workspace = rootOnlyWorkspaceKey(canonical)
			err = nil
		} else {
			workspace, created, err = s.createWorkspace(tx, canonical, identity)
		}
	} else if errors.Is(err, ErrIdentity) && opts.NoCreateRootMarker {
		// Even if a directory has an unrelated or absent marker, background
		// auto-snapshot falls back to root-only keying instead of failing or mutating cwd.
		workspace = rootOnlyWorkspaceKey(canonical)
		err = nil
	}
	if err != nil {
		return DeterministicSnapshot{}, err
	}

	if err := ensureDeterministicSnapshotsSchema(tx); err != nil {
		return DeterministicSnapshot{}, err
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO deterministic_snapshots(
			workspace, slot_key, kind, root, lane, host, host_session_id, session_path,
			goal, summary, card, char_count, truncated, redacted_count,
			anomaly_score, trigger_reason, section_status, captured_at, updated_at
		) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(workspace, slot_key) DO UPDATE SET
			kind=excluded.kind,
			root=excluded.root,
			lane=excluded.lane,
			host=excluded.host,
			host_session_id=excluded.host_session_id,
			session_path=excluded.session_path,
			goal=excluded.goal,
			summary=excluded.summary,
			card=excluded.card,
			char_count=excluded.char_count,
			truncated=excluded.truncated,
			redacted_count=excluded.redacted_count,
			anomaly_score=excluded.anomaly_score,
			trigger_reason=excluded.trigger_reason,
			section_status=excluded.section_status,
			captured_at=excluded.captured_at,
			updated_at=excluded.updated_at`,
		workspace, rec.SlotKey, rec.Kind, rec.Root, rec.Lane, rec.Host, rec.HostSessionID, rec.SessionPath,
		rec.Goal, rec.Summary, rec.Card, rec.CharCount, boolToInt(rec.Truncated), rec.RedactedCount,
		rec.AnomalyScore, rec.TriggerReason, statusJSON, rec.CapturedAt, rec.UpdatedAt,
	)
	if err != nil {
		return DeterministicSnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		commitFailed = true
		return DeterministicSnapshot{}, err
	}
	s.hasDeterministicSnapshotsTable = true
	return rec, nil
}

// ReadDeterministicSnapshot reads the latest matching safety-net snapshot for
// the given workspace root (with or without a formal workspace marker) and optional lane.
func (s *Store) ReadDeterministicSnapshot(ctx context.Context, root, lane string) (*DeterministicSnapshot, error) {
	return s.ReadDeterministicSnapshotWithOptions(ctx, root, lane, ReadOptions{})
}

// ReadDeterministicSnapshotWithOptions reads the latest matching safety-net
// snapshot with optional exclusion of the caller's own active session slot.
func (s *Store) ReadDeterministicSnapshotWithOptions(ctx context.Context, root, lane string, opts ReadOptions) (*DeterministicSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.hasDeterministicSnapshotsTable {
		return nil, ErrNotFound
	}
	if lane != "" && !namePattern.MatchString(lane) {
		return nil, ErrInvalidLane
	}
	canonical, identity, err := canonicalRoot(root)
	if err != nil {
		return nil, err
	}
	q := contextQueryer{ctx, s.db}
	workspace, wsErr := s.workspace(q, canonical, identity)
	if wsErr != nil && !errors.Is(wsErr, ErrNotFound) && !errors.Is(wsErr, ErrIdentity) {
		return nil, wsErr
	}
	ds, err := s.queryDeterministicSnapshot(q, workspace, canonical, lane, strings.TrimSpace(opts.ExcludeSlotKey))
	if err != nil {
		return nil, err
	}
	if ds == nil {
		return nil, ErrNotFound
	}
	return ds, nil
}

func (s *Store) queryDeterministicSnapshot(q queryer, workspace, canonicalRootPath, lane, excludeSlotKey string) (*DeterministicSnapshot, error) {
	if !s.hasDeterministicSnapshotsTable {
		return nil, nil
	}
	rootKey := rootOnlyWorkspaceKey(canonicalRootPath)

	// Match records stored under either the registered workspace ID or the
	// zero-pollution root-only key (so pre-registration auto-snapshots remain visible).
	scopeWhere := "(workspace=? OR workspace=? OR (root<>'' AND root=?))"
	baseArgs := []any{workspace, rootKey, canonicalRootPath}
	if workspace == "" {
		scopeWhere = "(workspace=? OR (root<>'' AND root=?))"
		baseArgs = []any{rootKey, canonicalRootPath}
	}

	queryRow := func(extraWhere string, extraArgs ...any) (*DeterministicSnapshot, error) {
		var ds DeterministicSnapshot
		var truncated int
		var statusJSON string
		args := append(append([]any{}, baseArgs...), extraArgs...)
		where := scopeWhere
		if extraWhere != "" {
			where += " AND " + extraWhere
		}
		err := q.QueryRow(`
			SELECT slot_key, kind, root, lane, host, host_session_id, session_path,
			       goal, summary, card, char_count, truncated, redacted_count,
			       anomaly_score, trigger_reason, section_status, captured_at, updated_at
			FROM deterministic_snapshots
			WHERE `+where+`
			ORDER BY captured_at DESC, updated_at DESC
			LIMIT 1`, args...).Scan(
			&ds.SlotKey, &ds.Kind, &ds.Root, &ds.Lane, &ds.Host, &ds.HostSessionID, &ds.SessionPath,
			&ds.Goal, &ds.Summary, &ds.Card, &ds.CharCount, &truncated, &ds.RedactedCount,
			&ds.AnomalyScore, &ds.TriggerReason, &statusJSON, &ds.CapturedAt, &ds.UpdatedAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		ds.Truncated = truncated != 0
		if statusJSON != "" {
			_ = json.Unmarshal([]byte(statusJSON), &ds.SectionStatus)
		}
		return &ds, nil
	}

	if lane != "" {
		// 1. Exact lane match first (explicitly captured --lane slot is never shadowed).
		ds, err := queryRow("lane=?", lane)
		if err != nil || ds != nil {
			return ds, err
		}
		// 2. Fall back to unscoped project/session safety-net slot (lane == '').
		// Exclude the caller's own active session slot when provided.
		if excludeSlotKey != "" {
			return queryRow("lane='' AND slot_key<>?", excludeSlotKey)
		}
		return queryRow("lane=''")
	}
	if excludeSlotKey != "" {
		return queryRow("slot_key<>?", excludeSlotKey)
	}
	return queryRow("")
}

func (s *Store) listRecentDeterministicSnapshots(ctx context.Context, workspace, canonicalRootPath string, limit int) ([]DeterministicSnapshotSummary, error) {
	if !s.hasDeterministicSnapshotsTable {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if limit <= 0 || limit > maxHistoryDeterministicSnapshots {
		limit = maxHistoryDeterministicSnapshots
	}
	rootKey := rootOnlyWorkspaceKey(canonicalRootPath)
	scopeWhere := "(workspace=? OR workspace=? OR (root<>'' AND root=?))"
	args := []any{workspace, rootKey, canonicalRootPath, limit}
	if workspace == "" {
		scopeWhere = "(workspace=? OR (root<>'' AND root=?))"
		args = []any{rootKey, canonicalRootPath, limit}
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT slot_key, host, trigger_reason, anomaly_score, char_count, captured_at
		FROM deterministic_snapshots
		WHERE `+scopeWhere+`
		ORDER BY captured_at DESC, updated_at DESC
		LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []DeterministicSnapshotSummary
	for rows.Next() {
		var item DeterministicSnapshotSummary
		if err := rows.Scan(&item.SlotKey, &item.Host, &item.TriggerReason, &item.AnomalyScore, &item.CharCount, &item.CapturedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func ensureDeterministicSnapshotsSchema(tx *sql.Tx) error {
	if _, err := tx.Exec(deterministicSnapshotsDDL); err != nil {
		return err
	}
	// Idempotently add Phase 2 columns if migrating an earlier Phase 1 table.
	cols := []struct {
		name string
		ddl  string
	}{
		{"root", "ALTER TABLE deterministic_snapshots ADD COLUMN root TEXT NOT NULL DEFAULT ''"},
		{"anomaly_score", "ALTER TABLE deterministic_snapshots ADD COLUMN anomaly_score REAL NOT NULL DEFAULT 0"},
		{"trigger_reason", "ALTER TABLE deterministic_snapshots ADD COLUMN trigger_reason TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range cols {
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM pragma_table_info('deterministic_snapshots') WHERE name=?", c.name).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if _, err := tx.Exec(c.ddl); err != nil {
				return err
			}
		}
	}
	return nil
}

func rootOnlyWorkspaceKey(canonicalRootPath string) string {
	return "root:" + digest([]byte(canonicalRootPath))[:24]
}

func snapshotFromDeterministic(root, lane string, ds *DeterministicSnapshot) Snapshot {
	cp := Checkpoint{
		Checkpoint: worklog.Checkpoint{
			Goal:    ds.Goal,
			Summary: ds.Summary,
		},
		Status: "active",
	}
	if cp.Goal == "" {
		cp.Goal = "Deterministic snapshot safety net"
	}
	if cp.Summary == "" {
		cp.Summary = fmt.Sprintf("deterministic_snapshot (%s) captured at %s", ds.Host, ds.CapturedAt)
	}
	clone := *ds
	clone.MissingFormal = true
	return Snapshot{
		Root:                  root,
		Lane:                  lane,
		ID:                    0,
		Generation:            0,
		Kind:                  KindDeterministicSnapshot,
		UpdatedAt:             ds.CapturedAt,
		Checkpoint:            cp,
		DeterministicSnapshot: &clone,
	}
}

func isTimestampNewer(candidate, baseline string) bool {
	ct, cerr := time.Parse(time.RFC3339Nano, candidate)
	bt, berr := time.Parse(time.RFC3339Nano, baseline)
	if cerr == nil && berr == nil {
		return ct.After(bt)
	}
	return candidate > baseline
}

func defaultDeterministicSlotKey(lane, host, hostSessionID string) string {
	if lane != "" {
		return "lane:" + lane
	}
	if hostSessionID != "" {
		h := host
		if h == "" {
			h = "unknown"
		}
		return "session:" + h + ":" + hostSessionID
	}
	return "project:default"
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
