package store

import (
	"fmt"
	"strings"
	"time"
)

type Session struct {
	ID        string  `json:"id"`
	Project   string  `json:"project"`
	Directory string  `json:"directory"`
	StartedAt string  `json:"started_at"`
	EndedAt   *string `json:"ended_at,omitempty"`
	Summary   *string `json:"summary,omitempty"`
	// Origin is transport provenance (host|operator|model|unknown), not an
	// authentication result.
	Origin string `json:"origin,omitempty"`
}

type Observation struct {
	ID              int64   `json:"id"`
	SyncID          string  `json:"sync_id"`
	SessionID       string  `json:"session_id"`
	Type            string  `json:"type"`
	MemoryClass     string  `json:"memory_class"`
	MemoryPath      string  `json:"memory_path,omitempty"`
	Abstract        string  `json:"abstract,omitempty"`
	Overview        string  `json:"overview,omitempty"`
	SummaryState    string  `json:"summary_state"`
	SummaryRevision int     `json:"summary_revision"`
	StaleAt         *string `json:"stale_at,omitempty"`
	StaleReason     *string `json:"stale_reason,omitempty"`
	Title           string  `json:"title"`
	Content         string  `json:"content"`
	ToolName        *string `json:"tool_name,omitempty"`
	Project         *string `json:"project,omitempty"`
	Scope           string  `json:"scope"`
	TopicKey        *string `json:"topic_key,omitempty"`
	RevisionCount   int     `json:"revision_count"`
	DuplicateCount  int     `json:"duplicate_count"`
	LastSeenAt      *string `json:"last_seen_at,omitempty"`
	ReviewAfter     *string `json:"review_after,omitempty"`
	ArchivedAt      *string `json:"archived_at,omitempty"`
	RecallCount     int     `json:"recall_count"`
	LastRecallAt    *string `json:"last_recall_at,omitempty"`
	Pinned          bool    `json:"-"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
	DeletedAt       *string `json:"deleted_at,omitempty"`
}

const (
	ObservationStateActive      = "active"
	ObservationStateNeedsReview = "needs_review"
	ObservationStateArchived    = "archived"

	// staleReasonContentChanged marks a summary invalidated by an edit to the
	// content it describes. It is the only stale reason a review can resolve;
	// dependency-driven staleness needs the source to be re-read.
	staleReasonContentChanged = "observation_content_changed"

	SummaryStateMissing = "missing"
	SummaryStateFresh   = "fresh"
	SummaryStateStale   = "stale"
)

const (
	MemoryClassOperational = "operational"
	MemoryClassUser        = "user"
	MemoryClassAgent       = "agent"
	MemoryClassProject     = "project"

	SearchProfileAll         = "all"
	SearchProfileSemantic    = "semantic"
	SearchProfileOperational = "operational"
)

// Session origins record which transport registered a session. They are
// provenance, not authentication: a host hook, operator CLI and model tool are
// different trust surfaces, but none of these values proves the caller's
// identity to a hostile same-UID process.
const (
	SessionOriginUnknown  = "unknown"
	SessionOriginModel    = "model"
	SessionOriginOperator = "operator"
	SessionOriginHost     = "host"
)

var sessionOriginRank = map[string]int{
	SessionOriginUnknown:  0,
	SessionOriginModel:    1,
	SessionOriginOperator: 2,
	SessionOriginHost:     3,
}

// NormalizeSessionOrigin maps unknown/empty values to the explicit unknown
// marker so new transports cannot silently inherit a trusted label.
func NormalizeSessionOrigin(origin string) string {
	switch strings.ToLower(strings.TrimSpace(origin)) {
	case SessionOriginHost:
		return SessionOriginHost
	case SessionOriginOperator:
		return SessionOriginOperator
	case SessionOriginModel:
		return SessionOriginModel
	default:
		return SessionOriginUnknown
	}
}

// strongerSessionOrigin keeps the strongest recorded provenance when the same
// session id is re-registered by another transport. It never downgrades.
func strongerSessionOrigin(existing, incoming string) string {
	existing = NormalizeSessionOrigin(existing)
	incoming = NormalizeSessionOrigin(incoming)
	if sessionOriginRank[incoming] > sessionOriginRank[existing] {
		return incoming
	}
	return existing
}

var knownProjectMemoryTypes = map[string]struct{}{
	"architecture": {},
	"bugfix":       {},
	"command":      {},
	"config":       {},
	"decision":     {},
	"discovery":    {},
	"file_change":  {},
	"file_read":    {},
	"manual":       {},
	"note":         {},
	"policy":       {},
	"reference":    {},
	"rule":         {},
	"search":       {},
	"tool_use":     {},
}

// MemoryClassForType deterministically classifies legacy observations. Unknown
// types remain project-scoped and are surfaced separately by diagnostics.
func MemoryClassForType(observationType string) string {
	switch strings.ToLower(strings.TrimSpace(observationType)) {
	case "checkpoint", "session_summary", "summary":
		return MemoryClassOperational
	case "preference", "user_fact":
		return MemoryClassUser
	case "learning", "pattern", "procedure", "experience":
		return MemoryClassAgent
	default:
		return MemoryClassProject
	}
}

// IsKnownMemoryType reports whether a type participates in the deterministic
// migration map. Unknown types still map safely to project memory.
func IsKnownMemoryType(observationType string) bool {
	typ := strings.ToLower(strings.TrimSpace(observationType))
	switch typ {
	case "checkpoint", "session_summary", "summary", "preference", "user_fact", "learning", "pattern", "procedure", "experience":
		return true
	}
	_, ok := knownProjectMemoryTypes[typ]
	return ok
}

func normalizeMemoryClass(value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	switch normalized {
	case MemoryClassOperational, MemoryClassUser, MemoryClassAgent, MemoryClassProject:
		return normalized, nil
	default:
		return "", fmt.Errorf("invalid memory_class %q: must be operational, user, agent, or project", value)
	}
}

func resolveMemoryClass(value, observationType string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return MemoryClassForType(observationType), nil
	}
	return normalizeMemoryClass(value)
}

// NormalizeMemoryPath validates a virtual memory path and binds its root to
// the observation class. Empty paths remain valid for legacy flat memories.
func NormalizeMemoryPath(memoryClass, value string) (string, error) {
	class, err := normalizeMemoryClass(memoryClass)
	if err != nil {
		return "", err
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if strings.HasPrefix(value, "/") || strings.HasSuffix(value, "/") || strings.Contains(value, `\`) {
		return "", fmt.Errorf("invalid memory_path %q: must be a normalized relative path", value)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid memory_path %q: control characters are not allowed", value)
		}
	}
	parts := strings.Split(value, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("invalid memory_path %q: empty and traversal segments are not allowed", value)
		}
	}
	if parts[0] != class {
		return "", fmt.Errorf("invalid memory_path %q: root must match memory_class %q", value, class)
	}
	return strings.Join(parts, "/"), nil
}

func normalizeSummaryFields(abstract, overview, state string, revision int) (string, int, error) {
	hasSummary := strings.TrimSpace(abstract) != "" || strings.TrimSpace(overview) != ""
	state = strings.ToLower(strings.TrimSpace(state))
	if state == "" {
		if hasSummary {
			state = SummaryStateFresh
		} else {
			state = SummaryStateMissing
		}
	}
	switch state {
	case SummaryStateMissing:
		if !hasSummary {
			revision = 0
		}
	case SummaryStateFresh, SummaryStateStale:
		if revision < 1 {
			revision = 1
		}
	default:
		return "", 0, fmt.Errorf("invalid summary_state %q", state)
	}
	return state, revision, nil
}

// EffectiveAbstract returns the explicit L0 summary or the legacy title fallback.
func (o Observation) EffectiveAbstract() string {
	if value := strings.TrimSpace(o.Abstract); value != "" {
		return value
	}
	return o.Title
}

// EffectiveOverview returns the explicit L1 summary or a bounded L2 preview.
func (o Observation) EffectiveOverview(limit int) string {
	value := strings.TrimSpace(o.Overview)
	if value == "" {
		value = o.Content
	}
	if limit <= 0 {
		limit = 500
	}
	return truncate(value, limit)
}

// State returns the virtual lifecycle state derived from dependency staleness
// and the scheduled review timestamp.
func (o Observation) State() string {
	if o.ArchivedAt != nil {
		return ObservationStateArchived
	}
	if o.StaleAt != nil && strings.TrimSpace(*o.StaleAt) != "" {
		return ObservationStateNeedsReview
	}
	if o.ReviewAfter == nil || strings.TrimSpace(*o.ReviewAfter) == "" {
		return ObservationStateActive
	}
	reviewAfter, err := parseObservationTime(*o.ReviewAfter)
	if err != nil {
		return ObservationStateActive
	}
	if !reviewAfter.After(time.Now().UTC()) {
		return ObservationStateNeedsReview
	}
	return ObservationStateActive
}

type SearchDowngrade struct {
	Requested string `json:"requested"`
	Applied   string `json:"applied"`
	Reason    string `json:"reason"`
}

type SearchResult struct {
	Observation
	RawBM25          *float64         `json:"raw_bm25,omitempty"`
	DetailDowngraded *SearchDowngrade `json:"detail_downgraded,omitempty"`
	Rank             float64          `json:"rank"`
	Score            float64          `json:"score,omitempty"`
	SelectedDetail   string           `json:"selected_detail,omitempty"`
	SelectedContent  string           `json:"selected_content,omitempty"`
	EstimatedTokens  int              `json:"estimated_tokens,omitempty"`
	SelectionReason  string           `json:"selection_reason,omitempty"`
	ScoreSource      string           `json:"score_source,omitempty"`
}

type SessionSummary struct {
	ID               string  `json:"id"`
	Project          string  `json:"project"`
	Directory        string  `json:"directory,omitempty"`
	StartedAt        string  `json:"started_at"`
	EndedAt          *string `json:"ended_at,omitempty"`
	Summary          *string `json:"summary,omitempty"`
	ObservationCount int     `json:"observation_count"`
}

type Stats struct {
	TotalSessions     int      `json:"total_sessions"`
	TotalObservations int      `json:"total_observations"`
	TotalPrompts      int      `json:"total_prompts"`
	Projects          []string `json:"projects"`
}

type MemoryClassificationTypeCount struct {
	Type  string `json:"type"`
	Count int    `json:"count"`
}

type MemoryClassificationStats struct {
	Total          int                             `json:"total"`
	ClassCounts    map[string]int                  `json:"class_counts"`
	AmbiguousTypes []MemoryClassificationTypeCount `json:"ambiguous_types"`
}

// StoreIdentity identifies one logical Engram SQLite store. StoreID is
// persisted inside the database, so it survives moves and online backups while
// independent databases cannot be silently confused with one another.
type StoreIdentity struct {
	StoreID      string `json:"store_id"`
	DataDir      string `json:"data_dir"`
	DatabasePath string `json:"database_path"`
}

// StoreIdentityMismatchError reports an expected-store handshake failure.
// Callers should treat this as fail-closed and must not retry against the same
// database without correcting the configured data directory or expected ID.
type StoreIdentityMismatchError struct {
	Expected string
	Actual   string
	Path     string
}

func (e *StoreIdentityMismatchError) Error() string {
	return fmt.Sprintf("%v: expected %q, opened %q at %s", ErrStoreIdentityMismatch, e.Expected, e.Actual, e.Path)
}

func (e *StoreIdentityMismatchError) Unwrap() error {
	return ErrStoreIdentityMismatch
}

type TimelineEntry struct {
	ID              int64   `json:"id"`
	SessionID       string  `json:"session_id"`
	Type            string  `json:"type"`
	MemoryClass     string  `json:"memory_class"`
	MemoryPath      string  `json:"memory_path,omitempty"`
	Abstract        string  `json:"abstract,omitempty"`
	Overview        string  `json:"overview,omitempty"`
	SummaryState    string  `json:"summary_state"`
	SummaryRevision int     `json:"summary_revision"`
	StaleAt         *string `json:"stale_at,omitempty"`
	StaleReason     *string `json:"stale_reason,omitempty"`
	Title           string  `json:"title"`
	Content         string  `json:"content"`
	ToolName        *string `json:"tool_name,omitempty"`
	Project         *string `json:"project,omitempty"`
	Scope           string  `json:"scope"`
	TopicKey        *string `json:"topic_key,omitempty"`
	RevisionCount   int     `json:"revision_count"`
	DuplicateCount  int     `json:"duplicate_count"`
	LastSeenAt      *string `json:"last_seen_at,omitempty"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
	DeletedAt       *string `json:"deleted_at,omitempty"`
	IsFocus         bool    `json:"is_focus"` // true for the anchor observation
}

type TimelineResult struct {
	Focus        Observation     `json:"focus"`        // The anchor observation
	Before       []TimelineEntry `json:"before"`       // Observations before the focus (chronological)
	After        []TimelineEntry `json:"after"`        // Observations after the focus (chronological)
	SessionInfo  *Session        `json:"session_info"` // Session that contains the focus observation
	TotalInRange int             `json:"total_in_range"`
}

type SearchOptions struct {
	Type                string `json:"type,omitempty"`
	Project             string `json:"project,omitempty"`
	Scope               string `json:"scope,omitempty"`
	Limit               int    `json:"limit,omitempty"`
	MatchMode           string `json:"match_mode,omitempty"` // "all" (default) | "any"
	RawFTS              bool   `json:"raw_fts,omitempty"`    // explicit opt-in to FTS5 syntax
	Profile             string `json:"profile,omitempty"`    // "all" (default) | "semantic" | "operational"
	Strategy            string `json:"strategy,omitempty"`   // "flat" (default) | "hierarchical" | "auto"
	Detail              string `json:"detail,omitempty"`     // "l0" | "l1"; empty preserves legacy previews
	TokenBudget         int    `json:"token_budget,omitempty"`
	RootPath            string `json:"root_path,omitempty"`
	MaxDepth            int    `json:"max_depth,omitempty"`
	Trace               bool   `json:"trace,omitempty"`
	ExplainEmpty        bool   `json:"explain_empty,omitempty"`
	IncludeStale        bool   `json:"include_stale,omitempty"`
	DeferRecallTracking bool   `json:"-"`
	readOnlyProjection  bool
	// Offset skips ranked results for pagination; it is applied after filtering
	// and ordering, so callers page through a stable ranking.
	Offset int `json:"offset,omitempty"`
	// Since/Until bound created_at. Accept "YYYY-MM-DD", "YYYY-MM-DD HH:MM:SS"
	// or RFC3339; they are normalized to the store's UTC text form. Until is
	// exclusive, so a date-only Until includes that whole day.
	Since string `json:"since,omitempty"`
	Until string `json:"until,omitempty"`
}

type AddObservationParams struct {
	SessionID   string `json:"session_id"`
	Type        string `json:"type"`
	Title       string `json:"title"`
	Content     string `json:"content"`
	ToolName    string `json:"tool_name,omitempty"`
	Project     string `json:"project,omitempty"`
	Scope       string `json:"scope,omitempty"`
	TopicKey    string `json:"topic_key,omitempty"`
	MemoryClass string `json:"memory_class,omitempty"`
	MemoryPath  string `json:"memory_path,omitempty"`
	Abstract    string `json:"abstract,omitempty"`
	Overview    string `json:"overview,omitempty"`
}

type UpdateObservationParams struct {
	Archived    *bool   `json:"archived,omitempty"`
	Type        *string `json:"type,omitempty"`
	Title       *string `json:"title,omitempty"`
	Content     *string `json:"content,omitempty"`
	Project     *string `json:"project,omitempty"`
	Scope       *string `json:"scope,omitempty"`
	TopicKey    *string `json:"topic_key,omitempty"`
	MemoryClass *string `json:"memory_class,omitempty"`
	MemoryPath  *string `json:"memory_path,omitempty"`
	Abstract    *string `json:"abstract,omitempty"`
	Overview    *string `json:"overview,omitempty"`
}

type Prompt struct {
	ID        int64  `json:"id"`
	SyncID    string `json:"sync_id"`
	SessionID string `json:"session_id"`
	Content   string `json:"content"`
	Project   string `json:"project,omitempty"`
	CreatedAt string `json:"created_at"`
}

type AddPromptParams struct {
	SessionID string `json:"session_id"`
	Content   string `json:"content"`
	Project   string `json:"project,omitempty"`
}

const (
	DefaultSyncTargetKey = "cloud"
	LocalChunkTargetKey  = "local"

	SyncLifecycleIdle     = "idle"
	SyncLifecyclePending  = "pending"
	SyncLifecycleRunning  = "running"
	SyncLifecycleHealthy  = "healthy"
	SyncLifecycleDegraded = "degraded"

	SyncEntitySession            = "session"
	SyncEntityObservation        = "observation"
	SyncEntityPrompt             = "prompt"
	SyncEntityRelation           = "relation"
	SyncEntityDependency         = "dependency"
	SyncEntityResourceDependency = "resource_dependency"

	SyncOpUpsert = "upsert"
	SyncOpDelete = "delete"

	SyncSourceLocal  = "local"
	SyncSourceRemote = "remote"

	// Decay defaults — months added to now() to compute review_after on new inserts.
	// expires_at is NULL for all types in Phase 1.
	decayDecisionMonths   = 6
	decayPolicyMonths     = 12
	decayPreferenceMonths = 3
)

// decayReviewAfterMonths maps observation type → month offset for review_after.
// Types absent from this map get review_after = NULL (Phase 1 behavior).
var decayReviewAfterMonths = map[string]int{
	"decision":   decayDecisionMonths,
	"policy":     decayPolicyMonths,
	"preference": decayPreferenceMonths,
}

const observationSelectColumns = `id, ifnull(sync_id, '') as sync_id, session_id, type, memory_class,
	       ifnull(memory_path, ''), ifnull(abstract, ''), ifnull(overview, ''), summary_state, summary_revision, stale_at, stale_reason,
	       title, content, tool_name, project, scope, topic_key, revision_count, duplicate_count, last_seen_at, review_after,
	       recall_count, last_recall_at, pinned, created_at, updated_at, deleted_at, archived_at`

type MemoryNode struct {
	SyncID          string  `json:"sync_id"`
	Project         string  `json:"project"`
	Scope           string  `json:"scope"`
	Path            string  `json:"path"`
	ParentPath      string  `json:"parent_path,omitempty"`
	Abstract        string  `json:"abstract,omitempty"`
	Overview        string  `json:"overview,omitempty"`
	ContentRevision int     `json:"content_revision"`
	SummaryRevision int     `json:"summary_revision"`
	SummaryState    string  `json:"summary_state"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
	DeletedAt       *string `json:"deleted_at,omitempty"`
}

const (
	DependencyStatusActive = "active"
	DependencyStatusStale  = "stale"
)

type MemoryDependency struct {
	ID                         int64  `json:"id"`
	SyncID                     string `json:"sync_id"`
	SourceObservationID        int64  `json:"source_observation_id"`
	SourceObservationSyncID    string `json:"source_observation_sync_id"`
	DependentObservationID     int64  `json:"dependent_observation_id"`
	DependentObservationSyncID string `json:"dependent_observation_sync_id"`
	Project                    string `json:"project"`
	Reason                     string `json:"reason,omitempty"`
	SourceRevision             int    `json:"source_revision"`
	Status                     string `json:"status"`
	CreatedAt                  string `json:"created_at"`
	UpdatedAt                  string `json:"updated_at"`
}

type AddMemoryDependencyParams struct {
	SourceObservationID    int64  `json:"source_observation_id"`
	DependentObservationID int64  `json:"dependent_observation_id"`
	Reason                 string `json:"reason,omitempty"`
}

type MemoryDependencyListOptions struct {
	Project                    string `json:"project,omitempty"`
	SourceObservationSyncID    string `json:"source_observation_sync_id,omitempty"`
	DependentObservationSyncID string `json:"dependent_observation_sync_id,omitempty"`
	Status                     string `json:"status,omitempty"`
	Limit                      int    `json:"limit,omitempty"`
}

type DependencyInvalidationResult struct {
	Processed int `json:"processed"`
	Remaining int `json:"remaining"`
}

type ResourceDependency struct {
	ID                         int64   `json:"id"`
	SyncID                     string  `json:"sync_id"`
	SourceRef                  string  `json:"source_ref"`
	DependentObservationID     int64   `json:"dependent_observation_id"`
	DependentObservationSyncID string  `json:"dependent_observation_sync_id"`
	Project                    string  `json:"project"`
	Reason                     string  `json:"reason,omitempty"`
	Status                     string  `json:"status"`
	ReplacementSourceRef       *string `json:"replacement_source_ref,omitempty"`
	CreatedAt                  string  `json:"created_at"`
	UpdatedAt                  string  `json:"updated_at"`
}

type AddResourceDependencyParams struct {
	SourceRef              string `json:"source_ref"`
	DependentObservationID int64  `json:"dependent_observation_id"`
	Project                string `json:"project"`
	Reason                 string `json:"reason,omitempty"`
}

type ResourceDependencyListOptions struct {
	Project                    string `json:"project,omitempty"`
	SourceRef                  string `json:"source_ref,omitempty"`
	DependentObservationSyncID string `json:"dependent_observation_sync_id,omitempty"`
	Status                     string `json:"status,omitempty"`
	Limit                      int    `json:"limit,omitempty"`
}

type NotifyResourceChangeParams struct {
	Project              string `json:"project"`
	SourceRef            string `json:"source_ref"`
	ReplacementSourceRef string `json:"replacement_source_ref,omitempty"`
	Reason               string `json:"reason,omitempty"`
}

type ResourceChangeResult struct {
	Matched int `json:"matched"`
	Staled  int `json:"staled"`
}

type RefreshResourceDependencyParams struct {
	SyncID    string `json:"sync_id"`
	Project   string `json:"project"`
	SourceRef string `json:"source_ref,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type SyncState struct {
	TargetKey           string  `json:"target_key"`
	Lifecycle           string  `json:"lifecycle"`
	LastEnqueuedSeq     int64   `json:"last_enqueued_seq"`
	LastAckedSeq        int64   `json:"last_acked_seq"`
	LastPulledSeq       int64   `json:"last_pulled_seq"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	BackoffUntil        *string `json:"backoff_until,omitempty"`
	LeaseOwner          *string `json:"lease_owner,omitempty"`
	LeaseUntil          *string `json:"lease_until,omitempty"`
	ReasonCode          *string `json:"reason_code,omitempty"`
	ReasonMessage       *string `json:"reason_message,omitempty"`
	LastError           *string `json:"last_error,omitempty"`
	UpdatedAt           string  `json:"updated_at"`
}

type SyncMutation struct {
	Seq        int64   `json:"seq"`
	TargetKey  string  `json:"target_key"`
	Entity     string  `json:"entity"`
	EntityKey  string  `json:"entity_key"`
	Op         string  `json:"op"`
	Payload    string  `json:"payload"`
	Source     string  `json:"source"`
	Project    string  `json:"project"`
	OccurredAt string  `json:"occurred_at"`
	AckedAt    *string `json:"acked_at,omitempty"`
}

type PendingSyncMutationProjectCount struct {
	Project      string `json:"project"`
	Count        int64  `json:"count"`
	PayloadBytes int64  `json:"payload_bytes"`
	MaxSeq       int64  `json:"-"`
}

const (
	UpgradeStagePlanned           = "planned"
	UpgradeStageDoctorReady       = "doctor_ready"
	UpgradeStageDoctorBlocked     = "doctor_blocked"
	UpgradeStageRepairApplied     = "repair_applied"
	UpgradeStageBootstrapEnrolled = "bootstrap_enrolled"
	UpgradeStageBootstrapPushed   = "bootstrap_pushed"
	UpgradeStageBootstrapVerified = "bootstrap_verified"
	UpgradeStageRolledBack        = "rolled_back"

	UpgradeRepairClassNone       = "none"
	UpgradeRepairClassReady      = "ready"
	UpgradeRepairClassRepairable = "repairable"
	UpgradeRepairClassBlocked    = "blocked"
	UpgradeRepairClassPolicy     = "policy"
)

type CloudUpgradeSnapshot struct {
	CloudConfigPresent bool   `json:"cloud_config_present"`
	CloudConfigJSON    string `json:"cloud_config_json,omitempty"`
	ProjectEnrolled    bool   `json:"project_enrolled"`
}

type CloudUpgradeState struct {
	Project          string               `json:"project"`
	Stage            string               `json:"stage"`
	RepairClass      string               `json:"repair_class"`
	Snapshot         CloudUpgradeSnapshot `json:"snapshot"`
	LastErrorCode    string               `json:"last_error_code,omitempty"`
	LastErrorMessage string               `json:"last_error_message,omitempty"`
	FindingsJSON     string               `json:"findings_json,omitempty"`
	AppliedActions   string               `json:"applied_actions,omitempty"`
	UpdatedAt        string               `json:"updated_at"`
}

type CloudUpgradeRepairReport struct {
	Class         string `json:"class"`
	ReasonCode    string `json:"reason_code"`
	Message       string `json:"message"`
	PlannedAction string `json:"planned_action,omitempty"`
	Applied       bool   `json:"applied"`
}

type CloudUpgradeLegacyMutationFinding struct {
	Seq        int64  `json:"seq"`
	Entity     string `json:"entity"`
	Op         string `json:"op"`
	ReasonCode string `json:"reason_code"`
	Message    string `json:"message"`
	Repairable bool   `json:"repairable"`
	RepairHint string `json:"repair_hint,omitempty"`
	EntityKey  string `json:"entity_key,omitempty"`
	TargetKey  string `json:"target_key,omitempty"`
	Project    string `json:"project,omitempty"`
}

type CloudUpgradeLegacyMutationReport struct {
	Project         string                              `json:"project"`
	RepairableCount int                                 `json:"repairable_count"`
	BlockedCount    int                                 `json:"blocked_count"`
	Findings        []CloudUpgradeLegacyMutationFinding `json:"findings,omitempty"`
}

const (
	UpgradeReasonRepairableLegacyMutationPayload = "upgrade_repairable_legacy_mutation_payload"
	UpgradeReasonBlockedLegacyMutationManual     = "upgrade_blocked_legacy_mutation_manual"
)

// EnrolledProject represents a project enrolled for cloud sync.
type EnrolledProject struct {
	Project    string `json:"project"`
	EnrolledAt string `json:"enrolled_at"`
}

type syncSessionPayload struct {
	ID         string  `json:"id"`
	Project    string  `json:"project"`
	Directory  string  `json:"directory,omitempty"`
	Origin     string  `json:"origin,omitempty"`
	StartedAt  string  `json:"started_at,omitempty"`
	EndedAt    *string `json:"ended_at,omitempty"`
	Summary    *string `json:"summary,omitempty"`
	Deleted    bool    `json:"deleted,omitempty"`
	DeletedAt  *string `json:"deleted_at,omitempty"`
	HardDelete bool    `json:"hard_delete,omitempty"`
}

type syncObservationPayload struct {
	ArchivedAt      *string `json:"archived_at,omitempty"`
	SyncID          string  `json:"sync_id"`
	SessionID       string  `json:"session_id"`
	Type            string  `json:"type"`
	MemoryClass     string  `json:"memory_class,omitempty"`
	MemoryPath      string  `json:"memory_path,omitempty"`
	Abstract        string  `json:"abstract,omitempty"`
	Overview        string  `json:"overview,omitempty"`
	SummaryState    string  `json:"summary_state,omitempty"`
	SummaryRevision int     `json:"summary_revision,omitempty"`
	StaleAt         *string `json:"stale_at,omitempty"`
	StaleReason     *string `json:"stale_reason,omitempty"`
	Title           string  `json:"title"`
	Content         string  `json:"content"`
	ToolName        *string `json:"tool_name,omitempty"`
	Project         *string `json:"project,omitempty"`
	Scope           string  `json:"scope"`
	TopicKey        *string `json:"topic_key,omitempty"`
	RevisionCount   int     `json:"revision_count"`
	DuplicateCount  int     `json:"duplicate_count"`
	LastSeenAt      *string `json:"last_seen_at,omitempty"`
	CreatedAt       string  `json:"created_at,omitempty"`
	UpdatedAt       string  `json:"updated_at,omitempty"`
	Deleted         bool    `json:"deleted,omitempty"`
	DeletedAt       *string `json:"deleted_at,omitempty"`
	HardDelete      bool    `json:"hard_delete,omitempty"`
}

type syncPromptPayload struct {
	SyncID     string  `json:"sync_id"`
	SessionID  string  `json:"session_id"`
	Content    string  `json:"content"`
	Project    *string `json:"project,omitempty"`
	CreatedAt  string  `json:"created_at,omitempty"`
	Deleted    bool    `json:"deleted,omitempty"`
	DeletedAt  *string `json:"deleted_at,omitempty"`
	HardDelete bool    `json:"hard_delete,omitempty"`
}

// syncRelationPayload is the wire format for a memory_relations row sent over
// the sync_mutations / cloud_mutations rails (entity = 'relation', op = 'upsert').
//
// Phase 2 design §1: 13-field subset of the 17-column memory_relations row.
// Excluded: id (local autoincrement, not portable), superseded_at,
// superseded_by_relation_id (Phase 3 supersede chain).
// omitempty matches the style of syncSessionPayload / syncObservationPayload.
type syncRelationPayload struct {
	SyncID         string   `json:"sync_id"`
	SourceID       string   `json:"source_id"`
	TargetID       string   `json:"target_id"`
	Relation       string   `json:"relation"`
	Reason         *string  `json:"reason,omitempty"`
	Evidence       *string  `json:"evidence,omitempty"`
	Confidence     *float64 `json:"confidence,omitempty"`
	JudgmentStatus string   `json:"judgment_status"`
	MarkedByActor  *string  `json:"marked_by_actor,omitempty"`
	MarkedByKind   *string  `json:"marked_by_kind,omitempty"`
	MarkedByModel  *string  `json:"marked_by_model,omitempty"`
	SessionID      *string  `json:"session_id,omitempty"`
	Project        string   `json:"project"`
	CreatedAt      string   `json:"created_at"`
	UpdatedAt      string   `json:"updated_at"`
}

type syncDependencyPayload struct {
	SyncID                     string `json:"sync_id"`
	SourceObservationSyncID    string `json:"source_observation_sync_id"`
	DependentObservationSyncID string `json:"dependent_observation_sync_id"`
	Project                    string `json:"project"`
	Reason                     string `json:"reason,omitempty"`
	SourceRevision             int    `json:"source_revision"`
	Status                     string `json:"status"`
	CreatedAt                  string `json:"created_at,omitempty"`
	UpdatedAt                  string `json:"updated_at,omitempty"`
}

type syncResourceDependencyPayload struct {
	SyncID                     string `json:"sync_id"`
	SourceRef                  string `json:"source_ref"`
	DependentObservationSyncID string `json:"dependent_observation_sync_id"`
	Project                    string `json:"project"`
	Reason                     string `json:"reason,omitempty"`
	Status                     string `json:"status"`
	ReplacementSourceRef       string `json:"replacement_source_ref,omitempty"`
	CreatedAt                  string `json:"created_at,omitempty"`
	UpdatedAt                  string `json:"updated_at,omitempty"`
}

// ExportData is the full serializable dump of the recalldock database.
type ExportData struct {
	ProjectIdentities    []RegisteredProject  `json:"project_identities,omitempty"`
	Version              string               `json:"version"`
	ExportedAt           string               `json:"exported_at"`
	Sessions             []Session            `json:"sessions"`
	Observations         []Observation        `json:"observations"`
	Prompts              []Prompt             `json:"prompts"`
	Dependencies         []MemoryDependency   `json:"dependencies,omitempty"`
	ResourceDependencies []ResourceDependency `json:"resource_dependencies,omitempty"`
}

// ─── Config ──────────────────────────────────────────────────────────────────

type Config struct {
	SQLiteBusyTimeout    time.Duration
	DataDir              string
	RequireExisting      bool
	ReadOnly             bool
	ExpectedStoreID      string
	MaxObservationLength int
	MaxContextResults    int
	MaxSearchResults     int
	DedupeWindow         time.Duration
	DependencyMaxDepth   int
}
