// Package sync implements git-friendly memory synchronization for Engram.
//
// Instead of a single large JSON file, memories are stored as compressed
// JSONL chunks with a manifest index. This design:
//
//   - Avoids git merge conflicts (each sync creates a NEW chunk, never modifies old ones)
//   - Keeps files small (each chunk is gzipped JSONL)
//   - Tracks what's been imported via chunk IDs (no duplicates)
//   - Works for teams (multiple devs create independent chunks)
//
// Directory structure:
//
//	.recalldock/
//	├── manifest.json          ← index of all chunks (small, mergeable)
//	├── chunks/
//	│   ├── a3f8c1d2.jsonl.gz ← chunk 1 (compressed)
//	│   ├── b7d2e4f1.jsonl.gz ← chunk 2
//	│   └── ...
//	└── recalldock.db              ← local working DB (gitignored)
package sync

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"recalldock.local/recalldock/internal/store"
)

var (
	osHostname     = os.Hostname
	storeGetSynced = func(s *store.Store, targetKey string) (map[string]bool, error) {
		return s.GetSyncedChunksForTarget(targetKey)
	}
	storeRecordSynced = func(s *store.Store, targetKey, chunkID string) error {
		return s.RecordSyncedChunkForTarget(targetKey, chunkID)
	}
)

// SyncResult is returned after a sync operation.
type SyncResult struct {
	ChunkID              string `json:"chunk_id,omitempty"`
	SessionsExported     int    `json:"sessions_exported"`
	ObservationsExported int    `json:"observations_exported"`
	PromptsExported      int    `json:"prompts_exported"`
	MutationsExported    int    `json:"mutations_exported"`
	IsEmpty              bool   `json:"is_empty"` // true if nothing new to sync
}

// ImportResult is returned after importing chunks.
type ImportResult struct {
	ChunksImported       int `json:"chunks_imported"`
	ChunksSkipped        int `json:"chunks_skipped"` // Already imported
	SessionsImported     int `json:"sessions_imported"`
	ObservationsImported int `json:"observations_imported"`
	PromptsImported      int `json:"prompts_imported"`
}

// ─── Syncer ──────────────────────────────────────────────────────────────────

// Syncer handles exporting and importing memory chunks.
type Syncer struct {
	store                 *store.Store
	syncDir               string    // Path to .recalldock/ in the project repo (kept for backward compat)
	transport             Transport // Pluggable I/O backend (filesystem, remote, etc.)
	cloudMode             bool
	project               string
	importProject         string
	importSessionProjects map[string]string
}

// New creates a Syncer with a FileTransport rooted at syncDir.
// This preserves the original constructor signature for backward compatibility.
func New(s *store.Store, syncDir string) *Syncer {
	return &Syncer{
		store:     s,
		syncDir:   syncDir,
		transport: NewFileTransport(syncDir),
	}
}

// NewLocal is an alias for New — creates a Syncer backed by the local filesystem.
// Preferred in call sites where the name makes the intent clearer.
func NewLocal(s *store.Store, syncDir string) *Syncer {
	return New(s, syncDir)
}

// NewWithTransport creates a Syncer with a custom Transport implementation.
// This is used for remote (cloud) sync where chunks travel over HTTP.
func NewWithTransport(s *store.Store, transport Transport) *Syncer {
	return &Syncer{
		store:     s,
		transport: transport,
	}
}

// NewCloudWithTransport creates a cloud-mode Syncer that enforces enrollment
// preflight checks before any transport/network operations.
func NewCloudWithTransport(s *store.Store, transport Transport, project string) *Syncer {
	project, _ = store.NormalizeProject(project)
	return &Syncer{
		store:     s,
		transport: transport,
		cloudMode: true,
		project:   strings.TrimSpace(project),
	}
}

// Status returns information about what would be synced.
func (sy *Syncer) Status() (localChunks int, remoteChunks int, pendingImport int, err error) {
	manifest, err := sy.readManifest()
	if err != nil {
		return 0, 0, 0, err
	}

	known, err := storeGetSynced(sy.store, sy.chunkTrackingTargetKey(""))
	if err != nil {
		return 0, 0, 0, err
	}

	remoteChunks = len(manifest.Chunks)
	localChunks = len(known)

	for _, entry := range manifest.Chunks {
		if !known[entry.ID] {
			pendingImport++
		}
	}

	return localChunks, remoteChunks, pendingImport, nil
}

func (sy *Syncer) ensureCloudPreflight(project string) error {
	if !sy.cloudMode {
		return nil
	}

	if sy.store == nil {
		return fmt.Errorf("cloud sync blocked: store is required")
	}

	projectName := strings.TrimSpace(project)
	if projectName == "" {
		projectName = sy.project
	}
	projectName, _ = store.NormalizeProject(projectName)
	if projectName == "" {
		return fmt.Errorf("cloud sync requires an explicit --project scope; --all is not supported in cloud mode")
	}

	enrolled, err := sy.store.IsProjectEnrolled(projectName)
	if err != nil {
		return fmt.Errorf("cloud sync enrollment preflight: %w", err)
	}
	if enrolled {
		return nil
	}

	message := fmt.Sprintf("project %q is not enrolled for cloud sync", projectName)
	_ = sy.store.MarkSyncBlocked(cloudTargetKey(projectName), "blocked_unenrolled", message)
	return fmt.Errorf("cloud sync blocked_unenrolled: %s", message)
}

func (sy *Syncer) chunkTrackingTargetKey(project string) string {
	if !sy.cloudMode {
		if sy.importProject != "" {
			return store.LocalChunkTargetKey + ":" + sy.importProject
		}
		return store.LocalChunkTargetKey
	}
	if sy.importProject != "" {
		return cloudTargetKey(sy.importProject)
	}
	projectName := strings.TrimSpace(project)
	if projectName == "" {
		projectName = sy.project
	}
	projectName, _ = store.NormalizeProject(projectName)
	return cloudTargetKey(projectName)
}

func cloudTargetKey(project string) string {
	project, _ = store.NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return store.DefaultSyncTargetKey
	}
	return fmt.Sprintf("%s:%s", store.DefaultSyncTargetKey, project)
}

func mutationIdentityKey(mutation store.SyncMutation) string {
	return fmt.Sprintf("%s:%s", mutation.Entity, strings.TrimSpace(mutation.EntityKey))
}

func decodeSyncPayloadForProject(payload []byte, dest any) error {
	trimmed := strings.TrimSpace(string(payload))
	if trimmed == "" {
		return fmt.Errorf("empty payload")
	}
	if trimmed[0] != '"' {
		return json.Unmarshal([]byte(trimmed), dest)
	}
	var encoded string
	if err := json.Unmarshal([]byte(trimmed), &encoded); err != nil {
		return err
	}
	return json.Unmarshal([]byte(encoded), dest)
}

// ─── Helpers ─────────────────────────────────────────────────────────────────

// GetUsername returns the current username for chunk attribution.
func GetUsername() string {
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	if u := os.Getenv("USERNAME"); u != "" {
		return u
	}
	hostname, _ := osHostname()
	if hostname != "" {
		return hostname
	}
	return "unknown"
}
