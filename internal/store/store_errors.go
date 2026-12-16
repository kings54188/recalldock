package store

import (
	"database/sql"
	"errors"
	"time"
)

var openDB = sql.Open

// sqliteConstraintForeignKey is the extended SQLite result code for a foreign-key
// constraint violation (SQLITE_CONSTRAINT_FOREIGNKEY = 787).
// See https://www.sqlite.org/rescode.html#constraint_foreignkey
const sqliteConstraintForeignKey = 787

const (
	sqlitePrimaryBusy   = 5
	sqlitePrimaryLocked = 6
)

var sqliteWriteRetryBackoffs = []time.Duration{
	10 * time.Millisecond,
	25 * time.Millisecond,
	50 * time.Millisecond,
}

// Sentinel errors returned by delete operations so callers can use errors.Is.
var (
	ErrStoreNotInitialized               = errors.New("store_not_initialized: selected database does not exist; check RECALLDOCK_DATA_DIR or run recalldock store init explicitly")
	ErrSessionNotFound                   = errors.New("session not found")
	ErrProjectBindingRequired            = errors.New("project binding required: bind this workspace or select an established project before starting a model session")
	ErrObservationVersionNotFound        = errors.New("observation version not found")
	ErrSessionScopeMismatch              = errors.New("session ID already belongs to another project/directory; use a new session ID")
	ErrSessionHasObservations            = errors.New("session still has observations")
	ErrSessionDeleteBlocked              = errors.New("session deletion is blocked while cloud sync enrollment is active")
	ErrObservationNotFound               = errors.New("observation not found")
	ErrPromptNotFound                    = errors.New("prompt not found")
	ErrProjectNotFound                   = errors.New("project not found")
	ErrStoreIdentityMismatch             = errors.New("store identity mismatch")
	ErrInvalidProjectMapping             = errors.New("invalid project mapping")
	ErrDependencySelfReference           = errors.New("memory dependency rejected: source and dependent are the same observation")
	ErrCrossProjectDependency            = errors.New("memory dependency rejected: observations are in different projects")
	ErrDependencyCycle                   = errors.New("memory dependency rejected: edge would create a cycle")
	ErrInvalidResourceSourceRef          = errors.New("resource dependency rejected: source_ref must be a bounded immutable reference with a scheme and sha256 suffix")
	ErrResourceDependencyProjectRequired = errors.New("resource dependency rejected: explicit project is required")
	ErrCrossProjectResourceDependency    = errors.New("resource dependency rejected: dependent observation is in a different project")
	ErrResourceDependencyNotFound        = errors.New("resource dependency not found")
	ErrResourceDependencyRequiresRefresh = errors.New("resource dependency is stale and requires explicit refresh")
)

// Sentinel errors for relation sync apply path (Phase 2).
var (
	// ErrRelationFKMissing is returned by applyRelationUpsertTx when one or
	// both observations referenced by the relation payload do not exist locally
	// yet. The caller must write the mutation to sync_apply_deferred and ACK
	// the sequence so the cursor does not stall.
	ErrRelationFKMissing = errors.New("relation FK precondition not met: referenced observation missing")

	// ErrCrossProjectRelation is returned by JudgeRelation when the source and
	// target observations belong to different projects. The write is rejected
	// entirely; no memory_relations row is created and no sync mutation is
	// enqueued.
	ErrCrossProjectRelation = errors.New("relation rejected: source and target observations are in different projects")

	// ErrApplyDead is returned when a deferred relation payload cannot be
	// decoded or fails a hard validation. The row is written to
	// sync_apply_deferred with apply_status='dead' and is never retried
	// automatically; Phase 3 adds a republish CLI.
	ErrApplyDead = errors.New("relation apply permanently failed: payload invalid or undecodable")
)

// ─── Types ───────────────────────────────────────────────────────────────────
