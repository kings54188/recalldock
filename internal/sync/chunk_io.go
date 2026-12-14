package sync

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"recalldock.local/recalldock/internal/store"
)

var (
	jsonMarshalChunk    = json.Marshal
	jsonMarshalManifest = json.MarshalIndent
)

// ─── Manifest & Chunk Data ──────────────────────────────────────────────────

// Manifest is the index file that lists all chunks.
// This is the only file git needs to diff/merge — it's small and append-only.
type Manifest struct {
	Version int          `json:"version"`
	Chunks  []ChunkEntry `json:"chunks"`
}

// ChunkEntry describes a single chunk in the manifest.
type ChunkEntry struct {
	ID        string `json:"id"`         // SHA-256 hash prefix (8 chars) of content
	CreatedBy string `json:"created_by"` // Username or machine identifier
	CreatedAt string `json:"created_at"` // ISO timestamp
	Sessions  int    `json:"sessions"`   // Number of sessions in chunk
	Memories  int    `json:"memories"`   // Number of observations in chunk
	Prompts   int    `json:"prompts"`    // Number of prompts in chunk
}

// ChunkData is the content of a single chunk file (JSONL entries).
type ChunkData struct {
	Sessions     []store.Session      `json:"sessions"`
	Observations []store.Observation  `json:"observations"`
	Prompts      []store.Prompt       `json:"prompts"`
	Mutations    []store.SyncMutation `json:"mutations,omitempty"`
}

// ─── Manifest & Chunk I/O ───────────────────────────────────────────────────

func (sy *Syncer) readManifest() (*Manifest, error) {
	m, err := sy.transport.ReadManifest()
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if err := checkJSONSize(data); err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	return m, nil
}

func (sy *Syncer) writeManifest(m *Manifest) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := checkJSONSize(data); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	return sy.transport.WriteManifest(m)
}

func (sy *Syncer) readChunk(id string) ([]byte, error) {
	data, err := sy.transport.ReadChunk(id)
	if err != nil {
		return nil, err
	}
	if err := checkJSONSize(data); err != nil {
		return nil, err
	}
	return data, nil
}

// ManifestSummary returns a human-readable summary of the manifest.
func ManifestSummary(m *Manifest) string {
	if len(m.Chunks) == 0 {
		return "No chunks synced yet."
	}

	totalMemories := 0
	totalSessions := 0
	authors := make(map[string]int)

	for _, c := range m.Chunks {
		totalMemories += c.Memories
		totalSessions += c.Sessions
		authors[c.CreatedBy]++
	}

	// Sort authors for consistent output
	authorList := make([]string, 0, len(authors))
	for a := range authors {
		authorList = append(authorList, a)
	}
	sort.Strings(authorList)

	authorStrs := make([]string, 0, len(authorList))
	for _, a := range authorList {
		authorStrs = append(authorStrs, fmt.Sprintf("%s (%d chunks)", a, authors[a]))
	}

	return fmt.Sprintf(
		"%d chunks, %d memories, %d sessions — contributors: %s",
		len(m.Chunks), totalMemories, totalSessions,
		strings.Join(authorStrs, ", "),
	)
}
