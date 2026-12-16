package store

import (
	"database/sql"
	"encoding/json"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"testing/quick"
)

func FuzzSearchQueryPreparation(f *testing.F) {
	for _, seed := range []string{
		`alpha OR beta NOT gamma`, `"quoted" * ^ title:x`, "foo\x00bar",
		`连接池 OR 令牌`, `İstanbul Kelvin ﬁnance`, string([]byte{0xff, 0xfe}),
		`x'); DROP TABLE observations; --`, strings.Repeat(`a`, 4096),
	} {
		f.Add(seed)
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE VIRTUAL TABLE docs USING fts5(title, content, topic_key)`); err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, query string) {
		if len(query) > 4096 {
			t.Skip()
		}
		_ = NormalizeSearchQuery(query)
		for _, expr := range []string{sanitizeFTS(query), sanitizeFTSWithExplicitOR(query), sanitizeFTSWithExplicitNOT(query, "all"), sanitizeFTSWithExplicitNOT(query, "any"), cjkSearchExpressionForQuery(query, "all"), cjkSearchExpressionForQuery(query, "any")} {
			if expr == "" {
				continue
			}
			var count int
			if err := db.QueryRow(`SELECT count(*) FROM docs WHERE docs MATCH ?`, expr).Scan(&count); err != nil {
				t.Fatalf("generated invalid FTS from %q: %q: %v", query, expr, err)
			}
		}
		_, _, _ = splitDefaultSearchClauses(query)
		_, _ = literalQueryTerms(query)
	})
}

func TestLiteralFTSQueryHandlesNUL(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE VIRTUAL TABLE docs USING fts5(title, content, topic_key)`); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"foo\x00bar", "left\x00 right", string([]byte{'a', 0, 'b'})} {
		if _, err := db.Exec(`SELECT count(*) FROM docs WHERE docs MATCH ?`, sanitizeFTS(query)); err != nil {
			t.Errorf("query %q generated invalid FTS expression %q: %v", query, sanitizeFTS(query), err)
		}
	}
}

func TestExportImportExportRoundTripSyntheticProperties(t *testing.T) {
	cases := []struct{ title, content string }{
		{"ordinary", "plain synthetic content"},
		{`quotes ' "; DROP TABLE observations; --`, strings.Repeat("long but bounded 文本", 128)},
		{"malformed UTF-8 replacement", string([]byte{0xff, 0xfe, 'x'})},
	}
	for i, tc := range cases {
		t.Run(tc.title, func(t *testing.T) {
			source := newTestStore(t)
			session := "robust-session-" + string(rune('a'+i))
			if err := source.CreateSession(session, "synthetic", "/synthetic"); err != nil {
				t.Fatal(err)
			}
			if _, err := source.AddObservation(AddObservationParams{SessionID: session, Project: "synthetic", Type: "decision", Title: tc.title, Content: tc.content, Scope: "project"}); err != nil {
				t.Fatal(err)
			}
			data, err := source.Export()
			if err != nil {
				t.Fatal(err)
			}
			dst := newTestStore(t)
			if _, err := dst.Import(data); err != nil {
				t.Fatal(err)
			}
			again, err := dst.Export()
			if err != nil {
				t.Fatal(err)
			}
			if len(again.Sessions) != 1 || len(again.Observations) != 1 {
				t.Fatalf("round trip lost records: sessions=%d observations=%d", len(again.Sessions), len(again.Observations))
			}
			// JSON replaces each malformed UTF-8 byte with U+FFFD.
			wantTitle, wantContent := string([]rune(tc.title)), string([]rune(tc.content))
			if again.Observations[0].Title != wantTitle || again.Observations[0].Content != wantContent {
				t.Fatalf("round trip changed text: title=%q content=%q", again.Observations[0].Title, again.Observations[0].Content)
			}
		})
	}
}

func TestImportRoundTripGeneratedProperties(t *testing.T) {
	property := func(title, content string) bool {
		// Keep generated text valid for JSON; arbitrary UTF-8 is covered above.
		title, content = string([]rune(title)), string([]rune(content))
		project := "synthetic"
		data := &ExportData{
			Sessions:     []Session{{ID: "generated-session", Project: project, Directory: "/synthetic", StartedAt: "2026-01-01 00:00:00"}},
			Observations: []Observation{{SyncID: "generated-observation", SessionID: "generated-session", Project: &project, Type: "decision", Title: title, Content: content, Scope: "project", CreatedAt: "2026-01-01 00:00:00", UpdatedAt: "2026-01-01 00:00:00"}},
			Prompts:      []Prompt{{SyncID: "generated-prompt", SessionID: "generated-session", Project: project, Content: content, CreatedAt: "2026-01-01 00:00:00"}},
		}
		s := newTestStore(t)
		defer s.Close()
		if _, err := s.Import(data); err != nil {
			t.Log(err)
			return false
		}
		exported, err := s.Export()
		if err != nil {
			t.Log(err)
			return false
		}
		if len(exported.Sessions) != 1 || len(exported.Observations) != 1 || len(exported.Prompts) != 1 {
			return false
		}
		if exported.Observations[0].Title != title || exported.Observations[0].Content != content || exported.Prompts[0].Content != content {
			return false
		}
		other := newTestStore(t)
		defer other.Close()
		if _, err := other.Import(exported); err != nil {
			t.Log(err)
			return false
		}
		again, err := other.Export()
		if err != nil {
			t.Log(err)
			return false
		}
		exported.ExportedAt, again.ExportedAt = "", ""
		return reflect.DeepEqual(exported, again)
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 20, Rand: rand.New(rand.NewSource(20261215))}); err != nil {
		t.Fatal(err)
	}
}

func FuzzStoreImportJSON(f *testing.F) {
	for _, seed := range [][]byte{[]byte(`{}`), []byte(`{"sessions":null,"observations":[],"prompts":[]}`), []byte(`{"sessions":[null]}`), []byte{0xff, '{', '}'},
		[]byte(`{"sessions":[{"id":"s","project":"synthetic","directory":"/synthetic","started_at":"2026-01-01 00:00:00"}],"observations":[{"sync_id":"o","session_id":"s","type":"decision","title":"seed","content":"'); DROP TABLE observations; --","created_at":"2026-01-01 00:00:00","updated_at":"2026-01-01 00:00:00"}]}`)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64<<10 {
			t.Skip()
		}
		var data ExportData
		if err := json.Unmarshal(raw, &data); err != nil {
			return
		}
		s := newTestStore(t)
		_, importErr := s.Import(&data)
		exported, err := s.Export()
		if err != nil {
			t.Fatal(err)
		}
		if importErr != nil {
			if len(exported.Sessions)+len(exported.Observations)+len(exported.Prompts)+len(exported.Dependencies)+len(exported.ResourceDependencies)+len(exported.ProjectIdentities) != 0 {
				t.Fatal("failed import left partial data")
			}
			return
		}
		if _, err := s.Import(exported); err != nil {
			t.Fatalf("exported data cannot be replayed: %v", err)
		}
		after, err := s.Export()
		if err != nil {
			t.Fatal(err)
		}
		exported.ExportedAt, after.ExportedAt = "", ""
		if !reflect.DeepEqual(exported, after) {
			t.Fatal("replay changed exported state")
		}
	})
}
