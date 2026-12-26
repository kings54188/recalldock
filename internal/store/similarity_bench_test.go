package store

import (
	"fmt"
	"path/filepath"
	"testing"
)

var similarityTokensBenchSink map[string]struct{}

func BenchmarkSimilarityTokens(b *testing.B) {
	text := "RecallDock 数据库连接池策略 connection pooling strategy 检索排序与缓存失效控制 verification receipt audit trail"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		similarityTokensBenchSink = similarityTokens(text)
	}
}

func BenchmarkSimilarMemoryGroups(b *testing.B) {
	for _, n := range []int{100, 400} {
		b.Run(fmt.Sprintf("N%d", n), func(b *testing.B) {
			s, err := New(FallbackConfig(filepath.Join(b.TempDir(), "data")))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = s.Close() })
			if err := s.CreateSession("sim-bench", "sim-bench", "/synthetic/sim-bench"); err != nil {
				b.Fatal(err)
			}
			// Mix near-duplicate clusters (~10% of items) with distinct project notes
			// containing both English and CJK terms to mirror realistic project stores.
			for i := 0; i < n; i++ {
				var title, content string
				if i < n/10 {
					cluster := i / 2
					title = fmt.Sprintf("数据库备份策略 cluster-%d revision %d", cluster, i%2)
					content = fmt.Sprintf("数据库迁移前必须执行可逆备份并保存回滚校验文件 cluster-%d PostgreSQL WAL checkpoint verification step %d", cluster, i%2)
				} else {
					title = fmt.Sprintf("Unique architecture note alpha-%03d topic-%03d", i, i*7)
					content = fmt.Sprintf("Synthetic distinct specification item-%03d module-%03d describes subsystem %d behavior with token-%03d and 独立模块记录%d号说明", i, i*3, i, i*11, i)
				}
				if _, err := s.AddObservation(AddObservationParams{
					SessionID: "sim-bench",
					Project:   "sim-bench",
					Scope:     "project",
					Type:      "decision",
					Title:     title,
					Content:   content,
				}); err != nil {
					b.Fatal(err)
				}
			}
			groups, err := s.SimilarMemoryGroups("sim-bench", 0.6, 20)
			if err != nil || len(groups) == 0 {
				b.Fatalf("warmup: groups=%d err=%v", len(groups), err)
			}
			wantGroups := len(groups)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got, err := s.SimilarMemoryGroups("sim-bench", 0.6, 20)
				if err != nil || len(got) != wantGroups {
					b.Fatalf("SimilarMemoryGroups: got %d want %d err=%v", len(got), wantGroups, err)
				}
			}
		})
	}
}
