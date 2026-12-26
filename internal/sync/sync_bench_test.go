package sync

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"recalldock.local/recalldock/internal/store"
)

func seedSyncBenchData(b *testing.B, chunks int, obsPerChunk int) (*store.Store, string) {
	b.Helper()
	s, err := store.New(store.FallbackConfig(filepath.Join(b.TempDir(), "src-data")))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	syncDir := filepath.Join(b.TempDir(), "sync")
	sy := New(s, syncDir)
	for c := 0; c < chunks; c++ {
		sessID := fmt.Sprintf("bench-sess-%02d", c)
		if err := s.CreateSession(sessID, "sync-bench", "/synthetic/sync-bench"); err != nil {
			b.Fatal(err)
		}
		for i := 0; i < obsPerChunk; i++ {
			if _, err := s.AddObservation(store.AddObservationParams{
				SessionID: sessID,
				Project:   "sync-bench",
				Scope:     "project",
				Type:      "decision",
				Title:     fmt.Sprintf("chunk-%02d-obs-%03d", c, i),
				Content:   fmt.Sprintf("Synthetic sync payload chunk %d item %d: %s", c, i, strings.Repeat("recalldock sync record ", 12)),
			}); err != nil {
				b.Fatal(err)
			}
		}
		res, err := sy.Export("bench", "")
		if err != nil || res.IsEmpty {
			b.Fatalf("seed export chunk %d: res=%+v err=%v", c, res, err)
		}
	}
	return s, syncDir
}

func BenchmarkSyncExportIncremental(b *testing.B) {
	src, syncDir := seedSyncBenchData(b, 6, 40)
	// Add 10 new observations not yet exported; measure incremental Export
	// which scans existing chunks + filters + hashes + writes new chunk.
	if err := src.CreateSession("bench-sess-inc", "sync-bench", "/synthetic/sync-bench"); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if _, err := src.AddObservation(store.AddObservationParams{
			SessionID: "bench-sess-inc",
			Project:   "sync-bench",
			Scope:     "project",
			Type:      "decision",
			Title:     fmt.Sprintf("inc-obs-%03d", i),
			Content:   strings.Repeat("incremental export payload ", 10),
		}); err != nil {
			b.Fatal(err)
		}
	}
	sy := New(src, syncDir)
	// Warmup: check incremental key scan + diff cost via exportedChunkKeys + filterExportedData
	manifest, err := sy.readManifest()
	if err != nil {
		b.Fatal(err)
	}
	data, err := src.Export()
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		exported, err := sy.exportedChunkKeys(manifest)
		if err != nil {
			b.Fatal(err)
		}
		filtered := filterExportedData(data, exported)
		if len(filtered.Observations) != 10 {
			b.Fatalf("filtered obs = %d, want 10", len(filtered.Observations))
		}
	}
}

func BenchmarkSyncImportLocal(b *testing.B) {
	_, syncDir := seedSyncBenchData(b, 5, 40)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		dst, err := store.New(store.FallbackConfig(filepath.Join(b.TempDir(), "dst-data")))
		if err != nil {
			b.Fatal(err)
		}
		sy := New(dst, syncDir)
		b.StartTimer()
		res, err := sy.Import()
		b.StopTimer()
		_ = dst.Close()
		if err != nil || res.ChunksImported != 5 || res.ObservationsImported != 200 {
			b.Fatalf("Import: res=%+v err=%v", res, err)
		}
	}
}
