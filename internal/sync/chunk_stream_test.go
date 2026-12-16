package sync

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"recalldock.local/recalldock/internal/store"
	"strings"
	"testing"
)

func TestWriteChunkJSONMatchesMarshalBytes(t *testing.T) {
	cases := []ChunkData{
		{},
		{Sessions: []store.Session{}, Observations: []store.Observation{}, Prompts: []store.Prompt{}},
		{Sessions: []store.Session{{ID: "s", Directory: "/tmp", Project: "proj"}}, Observations: []store.Observation{{SyncID: "o", Title: "中文 \"quoted\""}}, Prompts: []store.Prompt{{SyncID: "p"}}, Mutations: []store.SyncMutation{{Entity: store.SyncEntityObservation, EntityKey: "o", Payload: "{\"x\":1}"}}},
	}
	for i, chunk := range cases {
		var got bytes.Buffer
		if err := writeChunkJSON(&got, &chunk); err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(chunk)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.Bytes(), want) {
			t.Fatalf("case %d streamed JSON differs\ngot:  %s\nwant: %s", i, got.Bytes(), want)
		}
	}
}

func gzipBytes(t *testing.T, chunks ...[]byte) []byte {
	t.Helper()
	var compressed bytes.Buffer
	for _, chunk := range chunks {
		gz := gzip.NewWriter(&compressed)
		if _, err := gz.Write(chunk); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return compressed.Bytes()
}

func TestReadGzipChunkSizeAndIntegrityBoundaries(t *testing.T) {
	prefix := []byte("{\"sessions\":[],\"observations\":[],\"prompts\":[]}")
	maxSized := append(append([]byte(nil), prefix...), bytes.Repeat([]byte{' '}, maxSyncJSONBytes-len(prefix))...)
	if _, err := readGzipChunk(bytes.NewReader(gzipBytes(t, maxSized)), "exact-limit"); err != nil {
		t.Fatalf("exactly %d bytes rejected: %v", maxSyncJSONBytes, err)
	}
	tooLarge := append(append([]byte(nil), maxSized...), ' ')
	if _, err := readGzipChunk(bytes.NewReader(gzipBytes(t, tooLarge)), "over-limit"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("over-limit chunk error = %v", err)
	}
	valid := gzipBytes(t, prefix)
	if _, err := readGzipChunk(bytes.NewReader(gzipBytes(t, prefix, []byte("  "))), "multi-member"); err != nil {
		t.Fatalf("valid concatenated gzip member rejected: %v", err)
	}
	valid[len(valid)-1] ^= 0xff
	if _, err := readGzipChunk(bytes.NewReader(valid), "bad-crc"); err == nil {
		t.Fatal("corrupt gzip trailer accepted")
	}
}

func TestReadGzipChunkRejectsContentAddressMismatch(t *testing.T) {
	payload := []byte(`{"sessions":[],"observations":[],"prompts":[]}`)
	if _, err := readGzipChunk(bytes.NewReader(gzipBytes(t, payload)), "deadbeef"); err == nil || !strings.Contains(err.Error(), "chunk ID mismatch") {
		t.Fatalf("expected content-address mismatch, got %v", err)
	}
}

func TestImportRejectsTamperedChunkBeforeWriting(t *testing.T) {
	for _, fileTransport := range []bool{true, false} {
		t.Run(fmt.Sprint("file=", fileTransport), func(t *testing.T) {
			s := newTestStore(t)
			original := ChunkData{Sessions: []store.Session{{ID: "audit-session", Project: "audit", Directory: "/synthetic/original", StartedAt: "2026-01-01 00:00:00"}}}
			raw, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(raw)
			id := fmt.Sprintf("%x", digest[:])[:8]
			manifest := &Manifest{Version: 1, Chunks: []ChunkEntry{{ID: id}}}
			original.Sessions[0].Directory = "/synthetic/tampered"
			var sy *Syncer
			if fileTransport {
				dir := t.TempDir()
				writeManifestFile(t, dir, manifest)
				writeLocalChunkFile(t, dir, id, original)
				sy = New(s, dir)
			} else {
				tampered, err := json.Marshal(original)
				if err != nil {
					t.Fatal(err)
				}
				transport := newFakeCloudTransport()
				transport.manifest = manifest
				transport.chunks[id] = tampered
				sy = NewWithTransport(s, transport)
			}
			if _, err := sy.Import(); err == nil || !strings.Contains(err.Error(), "chunk ID mismatch") {
				t.Fatalf("tampered import: %v", err)
			}
			if _, err := s.GetSession("audit-session"); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("tampered session was written: %v", err)
			}
			known, err := storeGetSynced(s, sy.chunkTrackingTargetKey(""))
			if err != nil || known[id] {
				t.Fatalf("tampered chunk tracking: %v, %v", known, err)
			}
		})
	}
}

func BenchmarkChunkJSON7MiB(b *testing.B) {
	chunk := ChunkData{Sessions: []store.Session{}, Prompts: []store.Prompt{}}
	const target = 7 << 20
	for i := 0; i < target/(32<<10); i++ {
		chunk.Observations = append(chunk.Observations, store.Observation{SyncID: fmt.Sprintf("obs-%d", i), Title: fmt.Sprintf("Synthetic observation %d", i), Content: strings.Repeat("synthetic JSONL retrieval synchronization payload ", 640)})
	}
	b.Run("marshal", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := json.Marshal(chunk); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("stream", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := writeChunkJSON(io.Discard, &chunk); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("marshal_gzip", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			raw, err := json.Marshal(chunk)
			if err != nil {
				b.Fatal(err)
			}
			_ = sha256.Sum256(raw)
			gz := gzip.NewWriter(io.Discard)
			if _, err := gz.Write(raw); err != nil {
				b.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("stream_gzip", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := writeChunkJSON(sha256.New(), &chunk); err != nil {
				b.Fatal(err)
			}
			gz := gzip.NewWriter(io.Discard)
			if err := writeChunkJSON(gz, &chunk); err != nil {
				b.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if err := writeChunkJSON(gz, &chunk); err != nil {
		b.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		b.Fatal(err)
	}
	compressedBytes := append([]byte(nil), compressed.Bytes()...)
	b.Run("read_all_unmarshal", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			gz, err := gzip.NewReader(bytes.NewReader(compressedBytes))
			if err != nil {
				b.Fatal(err)
			}
			raw, err := io.ReadAll(gz)
			if err != nil {
				b.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				b.Fatal(err)
			}
			var decoded ChunkData
			if err := json.Unmarshal(raw, &decoded); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("stream_decode", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			decoded, err := readGzipChunk(bytes.NewReader(compressedBytes), "benchmark")
			if err != nil || len(decoded.Observations) != len(chunk.Observations) {
				b.Fatalf("decode: %v", err)
			}
		}
	})
}
