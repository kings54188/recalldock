package sync

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"strings"
	"testing"
)

func FuzzSyncPackageParsing(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{"version":1,"chunks":[]}`),
		[]byte(`{"sessions":[],"observations":[],"prompts":[]}`),
		[]byte(`{bad`), []byte{0xff, 0xfe, '{', '}'},
		[]byte(`{"mutations":[{"payload":"'); DROP TABLE observations; --"}]}`),
	} {
		f.Add(seed)
	}
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write([]byte(`{"sessions":[],"observations":[],"prompts":[]}`)); err != nil {
		f.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		f.Fatal(err)
	}
	f.Add(compressed.Bytes())
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64<<10 {
			t.Skip()
		}
		var manifest Manifest
		if json.Unmarshal(raw, &manifest) == nil {
			reencoded, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			var roundTrip Manifest
			if err := json.Unmarshal(reencoded, &roundTrip); err != nil {
				t.Fatal(err)
			}
			canonical, err := json.Marshal(roundTrip)
			if err != nil || !bytes.Equal(canonical, reencoded) {
				t.Fatal("manifest JSON encoding is not stable")
			}
		}
		var chunk ChunkData
		if json.Unmarshal(raw, &chunk) == nil {
			reencoded, err := json.Marshal(chunk)
			if err != nil {
				t.Fatal(err)
			}
			var roundTrip ChunkData
			if err := json.Unmarshal(reencoded, &roundTrip); err != nil {
				t.Fatal(err)
			}
			canonical, err := json.Marshal(roundTrip)
			if err != nil || !bytes.Equal(canonical, reencoded) {
				t.Fatal("chunk JSON encoding is not stable")
			}
		}
		_, _ = readGzipStream(bytes.NewReader(raw))
	})
}

func FuzzSyncImport(f *testing.F) {
	for _, seed := range [][]byte{
		[]byte(`{}`),
		[]byte(`{"sessions":[{"id":"synthetic","project":"fuzz","directory":"/synthetic","started_at":"2026-01-01 00:00:00"}]}`),
		[]byte(`{"mutations":[{"entity":"observation","entity_key":"x","op":"upsert","payload":"null"}]}`),
		[]byte{0xff, '{', '}'},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64<<10 {
			t.Skip()
		}
		var chunk ChunkData
		if err := json.Unmarshal(raw, &chunk); err != nil {
			return
		}
		s := newTestStore(t)
		tr := newFakeCloudTransport()
		tr.manifest.Chunks = []ChunkEntry{{ID: "fuzz-chunk"}}
		tr.chunks["fuzz-chunk"] = raw
		sy := NewWithTransport(s, tr)
		if _, err := sy.Import(); err == nil {
			again, err := sy.Import()
			if err != nil || again.ChunksImported != 0 || again.ChunksSkipped != 1 {
				t.Fatalf("successful chunk replay changed tracking: %+v %v", again, err)
			}
		}
	})
}

func TestSyncGzipAdversarialInputs(t *testing.T) {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write([]byte(strings.Repeat("x", maxSyncJSONBytes+1))); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := readGzipStream(bytes.NewReader(buf.Bytes())); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversized expansion accepted: %v", err)
	}
	buf.Reset()
	w = gzip.NewWriter(&buf)
	if _, err := w.Write([]byte(`{"sessions":[]}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	valid := bytes.Clone(buf.Bytes())
	for _, raw := range [][]byte{valid[:len(valid)-1], append(bytes.Clone(valid), 0xff)} {
		if _, err := readGzipStream(bytes.NewReader(raw)); err == nil {
			t.Fatal("truncated or trailing garbage gzip accepted")
		}
	}
	valid[len(valid)-8] ^= 0xff
	if _, err := readGzipStream(bytes.NewReader(valid)); err == nil {
		t.Fatal("corrupt checksum accepted")
	}
}

func TestSyncChunkJSONLRoundTripSyntheticProperties(t *testing.T) {
	inputs := [][]byte{
		[]byte(`{"sessions":[],"observations":[],"prompts":[]}`),
		[]byte(`{"sessions":[{"id":"s","project":"synthetic","directory":"/tmp/synthetic","started_at":"2026-01-01 00:00:00"}],"observations":[],"prompts":[]}`),
	}
	for _, input := range inputs {
		path := t.TempDir()
		ft := NewFileTransport(path)
		if err := ft.WriteChunk("property-1", input, ChunkEntry{}); err != nil {
			t.Fatal(err)
		}
		got, err := ft.ReadChunk("property-1")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, input) {
			t.Fatalf("chunk round trip changed bytes: got %q want %q", got, input)
		}
	}
}

func TestDecodeChunkJSONRejectsNonObjects(t *testing.T) {
	for _, raw := range []string{"null", "[]", "\"string\"", "42", "true"} {
		if _, err := decodeChunkJSON(strings.NewReader(raw)); err == nil {
			t.Errorf("decodeChunkJSON(%q) accepted a non-object", raw)
		}
	}
}

func FuzzSyncChunkDecoder(f *testing.F) {
	for _, seed := range []string{
		"{\"sessions\":[],\"observations\":[],\"prompts\":[]}",
		"null", "[]", "\"object\"",
		"{\"sessions\":null,\"SESSIONS\":[],\"unknown\":{\"nested\":[1,true,null]}}",
		"{\"sessions\":[null]}", "{\"sessions\":{}}", "{\"mutations\":[{\"entity\":\"observation\",\"payload\":\"null\"}]}",
		strings.Repeat("[", 120) + "0" + strings.Repeat("]", 120), "{} trailing",
		string([]byte{'{', '"', 'x', '"', ':', 0xff, '}'}),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 1<<20 {
			t.Skip()
		}
		chunk, err := decodeChunkJSON(strings.NewReader(raw))
		if err != nil {
			return
		}
		encoded, err := json.Marshal(chunk)
		if err != nil {
			t.Fatal(err)
		}
		roundTrip, err := decodeChunkJSON(bytes.NewReader(encoded))
		if err != nil {
			t.Fatalf("decoded chunk did not reparse: %v", err)
		}
		canonical, err := json.Marshal(roundTrip)
		if err != nil || !bytes.Equal(encoded, canonical) {
			t.Fatalf("chunk encoding was unstable: %v", err)
		}
	})
}
