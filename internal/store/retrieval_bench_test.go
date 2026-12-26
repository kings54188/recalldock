package store

import (
	"fmt"
	"path/filepath"
	"testing"
)

var (
	cjkIndexTextBenchSink    string
	lexicalCoverageBenchSink float64
)

func BenchmarkCJKIndexText(b *testing.B) {
	text := "RecallDock 本地选择性记忆检索系统：支持全角 ＡＰＩ、连接池策略、WAL checkpoint 检查与跨项目知识隔离。"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		cjkIndexTextBenchSink = cjkIndexText(text)
	}
}

func BenchmarkLexicalCoverage(b *testing.B) {
	obs := SearchResult{
		Observation: Observation{
			Title:    "Database connection pool and WAL checkpoint policy",
			Content:  "Use pgxpool with bounded max connections, verify backup snapshots before schema migrations, and monitor SQLite WAL checkpoint contention during read-only diagnostics.",
			Abstract: "Connection pool and WAL checkpoint operational policy.",
			Overview: "Covers pgxpool sizing, migration backup requirements, and read-only SQLite diagnostic probes.",
		},
	}
	query := "pgxpool backup sqlite wal checkpoint diagnostics"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		cov, matched := lexicalCoverage(query, obs)
		if matched == 0 {
			b.Fatal("expected match")
		}
		lexicalCoverageBenchSink = cov
	}
}

func BenchmarkSearchDetailed(b *testing.B) {
	s, err := New(FallbackConfig(filepath.Join(b.TempDir(), "data")))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	if err := s.CreateSession("ret-bench", "ret-bench", "/synthetic/ret-bench"); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		path := fmt.Sprintf("project/architecture/area-%02d/item-%03d", i%10, i)
		content := fmt.Sprintf("Synthetic architecture note %d covering subsystem %d implementation details.", i, i%10)
		if i%20 == 0 {
			content += " gateway lease concurrency token budget 检索排序优化"
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID:  "ret-bench",
			Project:    "ret-bench",
			Scope:      "project",
			Type:       "decision",
			Title:      fmt.Sprintf("decision-%03d", i),
			Content:    content,
			MemoryPath: path,
		}); err != nil {
			b.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name     string
		strategy string
		query    string
	}{
		{"Flat_ASCII", SearchStrategyFlat, "gateway lease concurrency"},
		{"Hierarchical_ASCII", SearchStrategyHierarchical, "gateway lease concurrency"},
		{"Hierarchical_CJK", SearchStrategyHierarchical, "检索排序优化"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			opts := SearchOptions{
				Project:             "ret-bench",
				Scope:               "project",
				Strategy:            tc.strategy,
				Detail:              SearchDetailL1,
				Limit:               10,
				TokenBudget:         4000,
				DeferRecallTracking: true,
			}
			resp, err := s.SearchDetailed(tc.query, opts)
			if err != nil || len(resp.Results) == 0 {
				b.Fatalf("warmup %s: len=%d err=%v", tc.name, len(resp.Results), err)
			}
			want := len(resp.Results)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got, err := s.SearchDetailed(tc.query, opts)
				if err != nil || len(got.Results) != want {
					b.Fatalf("%s: got %d want %d err=%v", tc.name, len(got.Results), want, err)
				}
			}
		})
	}
}
