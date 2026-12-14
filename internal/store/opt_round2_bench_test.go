package store

import (
	"fmt"
	"testing"
)

func BenchmarkOptRound2Search(b *testing.B) {
	for _, size := range []int{3000, 10000, 50000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			s, err := New(FallbackConfig(b.TempDir()))
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			if err := s.CreateSession("opt", "opt", "/synthetic/opt"); err != nil {
				b.Fatal(err)
			}
			tx, err := s.db.Begin()
			if err != nil {
				b.Fatal(err)
			}
			stmt, err := tx.Prepare(`INSERT INTO observations(sync_id,session_id,type,title,content,project,scope,memory_class) VALUES(?,?,?,?,?,?,?,?)`)
			if err != nil {
				b.Fatal(err)
			}
			for i := 0; i < size; i++ {
				body := fmt.Sprintf("Synthetic record %d describes connection pooling retrieval", i)
				if i%20 == 0 {
					body += " 池化连接策略"
				}
				if _, err := stmt.Exec(fmt.Sprint(i), "opt", "decision", fmt.Sprintf("记录 %d", i), body, "opt", "project", "project"); err != nil {
					b.Fatal(err)
				}
			}
			stmt.Close()
			if err := tx.Commit(); err != nil {
				b.Fatal(err)
			}
			opts := SearchOptions{Project: "opt", Limit: 10, DeferRecallTracking: true}
			b.Run("preview_warm", func(b *testing.B) {
				if _, err := s.SearchPreview("池", opts); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := s.SearchPreview("池", opts); err != nil {
						b.Fatal(err)
					}
				}
			})
			if _, err := s.Search("池", opts); err != nil {
				b.Fatal(err)
			}
			b.Run("single_miss", func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := s.Search("罕", opts); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
