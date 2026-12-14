package sync

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"recalldock.local/recalldock/internal/store"
)

// decodeChunkJSON consumes array members individually so json.Decoder does
// not retain a buffer for the entire chunk. Import still applies the complete
// decoded ChunkData in the existing atomic transaction.
func decodeChunkJSON(r io.Reader) (ChunkData, error) {
	var chunk ChunkData
	dec := json.NewDecoder(r)
	token, err := dec.Token()
	if err != nil {
		return chunk, err
	}
	if token != nil && token != json.Delim('{') {
		return chunk, fmt.Errorf("chunk must be an object")
	}
	if token != nil {
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return chunk, err
			}
			switch strings.ToLower(key.(string)) {
			case "sessions":
				chunk.Sessions, err = decodeChunkArray[store.Session](dec)
			case "observations":
				chunk.Observations, err = decodeChunkArray[store.Observation](dec)
			case "prompts":
				chunk.Prompts, err = decodeChunkArray[store.Prompt](dec)
			case "mutations":
				chunk.Mutations, err = decodeChunkArray[store.SyncMutation](dec)
			default:
				var ignored json.RawMessage
				err = dec.Decode(&ignored)
			}
			if err != nil {
				return chunk, err
			}
		}
		if _, err := dec.Token(); err != nil {
			return chunk, err
		}
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("unexpected data after chunk")
		}
		return chunk, err
	}
	return chunk, nil
}

func decodeChunkArray[T any](dec *json.Decoder) ([]T, error) {
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if token == nil {
		return nil, nil
	}
	if token != json.Delim('[') {
		return nil, fmt.Errorf("chunk field must be an array")
	}
	items := []T{}
	for dec.More() {
		var item T
		if err := dec.Decode(&item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	_, err = dec.Token()
	return items, err
}

func (sy *Syncer) readChunkData(id string) (ChunkData, error) {
	if ft, ok := sy.transport.(*FileTransport); ok {
		return ft.readChunkData(id)
	}
	raw, err := sy.readChunk(id)
	if err != nil {
		return ChunkData{}, err
	}
	var chunk ChunkData
	if err := json.Unmarshal(raw, &chunk); err != nil {
		return ChunkData{}, fmt.Errorf("parse chunk %s: %w", id, err)
	}
	return chunk, nil
}

func (ft *FileTransport) readChunkData(id string) (ChunkData, error) {
	if err := validateChunkID(id); err != nil {
		return ChunkData{}, err
	}
	f, err := os.OpenInRoot(ft.syncDir, filepath.Join("chunks", id+".jsonl.gz"))
	if err != nil {
		if os.IsNotExist(err) {
			if e := validateDirectoryChain(filepath.Join(ft.syncDir, "chunks")); e != nil {
				return ChunkData{}, e
			}
			return ChunkData{}, ErrChunkNotFound
		}
		return ChunkData{}, err
	}
	defer f.Close()
	return readGzipChunk(f, id)
}

func readGzipChunk(r io.Reader, id string) (ChunkData, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return ChunkData{}, err
	}
	defer gz.Close()
	hash := sha256.New()
	limited := &io.LimitedReader{R: io.TeeReader(gz, hash), N: maxSyncJSONBytes + 1}
	chunk, parseErr := decodeChunkJSON(limited)
	// Always read through EOF for the original CRC, concatenated-member and
	// decompressed size checks, including malformed or trailing JSON input.
	_, readErr := io.Copy(io.Discard, limited)
	if readErr != nil {
		return ChunkData{}, readErr
	}
	if limited.N == 0 {
		return ChunkData{}, fmt.Errorf("sync JSON exceeds %d-byte limit; split the data into smaller chunks", maxSyncJSONBytes)
	}
	if parseErr != nil {
		return ChunkData{}, fmt.Errorf("parse chunk %s: %w", id, parseErr)
	}
	if err := validateChunkDigest(id, hash.Sum(nil)); err != nil {
		return ChunkData{}, err
	}
	return chunk, nil
}
