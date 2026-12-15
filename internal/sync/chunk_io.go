package sync

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"recalldock.local/recalldock/internal/store"
)

var (
	jsonMarshalChunk    = json.Marshal
	jsonMarshalManifest = json.MarshalIndent
	jsonEncodeChunkItem = func(encoder *json.Encoder, value any) error { return encoder.Encode(value) }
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
	hash := sha256.Sum256(data)
	if err := validateChunkDigest(id, hash[:]); err != nil {
		return nil, err
	}
	return data, nil
}

// Legacy packages may use descriptive IDs. Content-addressed IDs must still
// match their bytes before a chunk can be applied or marked as synchronized.
func validateChunkDigest(id string, digest []byte) error {
	if len(id) != 8 {
		return nil
	}
	if _, err := hex.DecodeString(id); err != nil {
		return nil
	}
	if !strings.EqualFold(id, hex.EncodeToString(digest)[:8]) {
		return fmt.Errorf("chunk ID mismatch: %s", id)
	}
	return nil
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

// writeChunkJSON writes compact ChunkData JSON with only one entity encoded at a time.
func writeChunkJSON(w io.Writer, chunk *ChunkData) error {
	if _, err := io.WriteString(w, "{"); err != nil {
		return err
	}
	fields := 0
	field := func(name string, isNil bool, n int, item func(int) error) error {
		if fields > 0 {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		fields++
		key, _ := json.Marshal(name)
		if _, err := w.Write(key); err != nil {
			return err
		}
		if _, err := io.WriteString(w, ":"); err != nil {
			return err
		}
		if isNil {
			_, err := io.WriteString(w, "null")
			return err
		}
		if _, err := io.WriteString(w, "["); err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			if i > 0 {
				if _, err := io.WriteString(w, ","); err != nil {
					return err
				}
			}
			if err := item(i); err != nil {
				return err
			}
		}
		_, err := io.WriteString(w, "]")
		return err
	}
	// Reuse the encoder's output buffer for each entity. json.Marshal returns a
	// fresh byte slice per row; on large chunks that copy-heavy path creates a
	// large volume of short-lived allocations. Encoder output is the same compact
	// JSON followed by one newline, which is omitted to preserve the canonical
	// chunk bytes and content-addressed ID.
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	write := func(v any) error {
		encoded.Reset()
		if err := jsonEncodeChunkItem(encoder, v); err != nil {
			return fmt.Errorf("marshal chunk: %w", err)
		}
		b := encoded.Bytes()
		if len(b) == 0 || b[len(b)-1] != '\n' {
			return fmt.Errorf("marshal chunk: encoder omitted trailing newline")
		}
		_, err := w.Write(b[:len(b)-1])
		return err
	}
	if err := field("sessions", chunk.Sessions == nil, len(chunk.Sessions), func(i int) error { return write(chunk.Sessions[i]) }); err != nil {
		return err
	}
	if err := field("observations", chunk.Observations == nil, len(chunk.Observations), func(i int) error { return write(chunk.Observations[i]) }); err != nil {
		return err
	}
	if err := field("prompts", chunk.Prompts == nil, len(chunk.Prompts), func(i int) error { return write(chunk.Prompts[i]) }); err != nil {
		return err
	}
	if len(chunk.Mutations) > 0 {
		if err := field("mutations", false, len(chunk.Mutations), func(i int) error { return write(chunk.Mutations[i]) }); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "}")
	return err
}
