package store

import (
	"fmt"
	"path/filepath"
	"testing"
)

var qualityQuerySink string
var qualityTermsSink []string

func BenchmarkQualityNormalizeQuery(b *testing.B) {
	query := "RecallDock Ａuth session 检索 ｃａｃｈｅ"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		qualityQuerySink = NormalizeSearchQuery(query)
	}
}

func BenchmarkQualitySearchTerms(b *testing.B) {
	query := "RecallDock query parsing preserves auth-session tokens and CJK 检索"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		qualityTermsSink = searchTerms(query)
	}
}

// Setup, migrations, and warmup are excluded; each sample uses synthetic data
// in a fresh database. Preview avoids recall writes changing the workload.
func BenchmarkQualitySearchPreview(b *testing.B) {
	for _, tc := range []struct{ name, query string }{
		{"ASCII", "qualityneedle"},
		{"CJK", "质量基准"},
		{"SingleCJK", "质"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s, err := New(FallbackConfig(filepath.Join(b.TempDir(), "data")))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = s.Close() })
			if err := s.CreateSession("quality-bench", "quality-bench", "/synthetic/quality-bench"); err != nil {
				b.Fatal(err)
			}
			for i := 0; i < 128; i++ {
				content := fmt.Sprintf("synthetic unrelated document %d", i)
				if i%16 == 0 {
					content += " qualityneedle 质量基准检索"
				}
				if _, err := s.AddObservation(AddObservationParams{
					SessionID: "quality-bench", Project: "quality-bench", Scope: "project",
					Type: "decision", Title: fmt.Sprintf("synthetic-%03d", i), Content: content,
				}); err != nil {
					b.Fatal(err)
				}
			}
			opts := SearchOptions{Project: "quality-bench", Scope: "project", Limit: 10}
			if rows, err := s.SearchPreview(tc.query, opts); err != nil || len(rows) != 8 {
				b.Fatalf("warmup: want 8 matches, got %d: %v", len(rows), err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if rows, err := s.SearchPreview(tc.query, opts); err != nil || len(rows) != 8 {
					b.Fatalf("search: want 8 matches, got %d: %v", len(rows), err)
				}
			}
		})
	}
}
