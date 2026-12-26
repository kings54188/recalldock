package store

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

func TestSimilarMemoryGroupsFindsNearDuplicates(t *testing.T) {
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateSession("sim-session", "sim-proj", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	add := func(title, content string) int64 {
		id, err := s.AddObservation(AddObservationParams{SessionID: "sim-session", Type: "experience", Title: title, Content: content, Project: "sim-proj"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := add("验证要区分已证实未证实", "诊断结论必须区分已证实与未证实，并以当前磁盘为准。")
	second := add("结论区分已证实未证实", "诊断结论要区分已证实/未证实，并以当前磁盘、进程为准，不要拿记忆当事实。")
	unrelated := add("CMake rpath 绝对路径", "CMake 产物的 rpath 是绝对路径，移动 build 目录后需要重新设置。")
	archived := add("已归档的近似条目", "诊断结论必须区分已证实与未证实，并以当前磁盘为准。")
	selected, err := s.SelectObservationForEdit(archived)
	if err != nil {
		t.Fatal(err)
	}
	flag := true
	if _, err := s.UpdateObservationCAS(archived, selected.SnapshotSHA256, UpdateObservationParams{Archived: &flag}, "similar test", ""); err != nil {
		t.Fatal(err)
	}

	groups, err := s.SimilarMemoryGroups("sim-proj", 0.5, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 {
		t.Fatalf("groups = %d, want 1: %+v", len(groups), groups)
	}
	group := groups[0]
	if len(group.Observations) != 2 {
		t.Fatalf("group members = %d, want 2", len(group.Observations))
	}
	if group.SuggestedTarget != second {
		t.Fatalf("suggested target = %d, want longest #%d", group.SuggestedTarget, second)
	}
	for _, observation := range group.Observations {
		if observation.ID == archived || observation.ID == unrelated {
			t.Fatalf("group leaked archived/unrelated #%d: %+v", observation.ID, group)
		}
	}
	if !strings.Contains(group.Observations[0].Title+group.Observations[1].Title, "证实") {
		t.Fatalf("unexpected group: %+v", group)
	}

	high, err := s.SimilarMemoryGroups("sim-proj", 0.95, 10)
	if err != nil || len(high) != 0 {
		t.Fatalf("high threshold should not group: %+v %v", high, err)
	}
	if _, err := s.SimilarMemoryGroups("", 0.6, 10); err == nil {
		t.Fatal("empty project should be refused")
	}
	nanGroups, err := s.SimilarMemoryGroups("sim-proj", math.NaN(), 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range nanGroups {
		for _, obs := range group.Observations {
			if obs.ID == unrelated {
				t.Fatal("NaN threshold grouped unrelated memory")
			}
		}
	}
	_ = first
}

func TestObservationsCreatedBetweenFiltersBeforeLimit(t *testing.T) {
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateSession("range-session", "range-proj", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, 0, 3)
	for i := 0; i < 3; i++ {
		id, err := s.AddObservation(AddObservationParams{SessionID: "range-session", Type: "experience", Title: fmt.Sprintf("range item %d", i), Content: "bounded range filtering test content", Project: "range-proj"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	for i, stamp := range []string{"2026-01-01 00:00:00", "2026-01-02 00:00:00", "2026-02-01 00:00:00"} {
		if _, err := s.db.Exec(`UPDATE observations SET created_at=? WHERE id=?`, stamp, ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ObservationsCreatedBetween("range-proj", "2026-01-01 00:00:00", "2026-01-03 00:00:00", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != ids[1] {
		t.Fatalf("range result = %+v, want only newest in-range #%d", got, ids[1])
	}
	if _, err := s.ObservationsCreatedBetween("", "", "", 1); err == nil {
		t.Fatal("empty project must be rejected")
	}
}

func naiveSimilarMemoryGroups(recent []Observation, threshold float64, limit int) []SimilarMemoryGroup {
	type doc struct {
		obs    Observation
		tokens map[string]struct{}
	}
	docs := make([]doc, 0, len(recent))
	for _, obs := range recent {
		if obs.State() != ObservationStateActive {
			continue
		}
		toks := similarityTokens(obs.Title + " " + obs.EffectiveAbstract() + " " + obs.Content)
		if len(toks) < 3 {
			continue
		}
		docs = append(docs, doc{obs: obs, tokens: toks})
	}
	parent := make([]int, len(docs))
	for i := range parent {
		parent[i] = i
	}
	find := func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	for i := 0; i < len(docs); i++ {
		for j := i + 1; j < len(docs); j++ {
			if memorySimilarity(docs[i].tokens, docs[j].tokens) >= threshold {
				ra, rb := find(i), find(j)
				if ra != rb {
					parent[rb] = ra
				}
			}
		}
	}
	groups := map[int][]int{}
	for i := range docs {
		groups[find(i)] = append(groups[find(i)], i)
	}
	out := make([]SimilarMemoryGroup, 0, len(groups))
	for _, members := range groups {
		if len(members) < 2 {
			continue
		}
		// Match deterministic order of SimilarMemoryGroups.
		for a := 0; a < len(members); a++ {
			for b := a + 1; b < len(members); b++ {
				if members[b] < members[a] {
					members[a], members[b] = members[b], members[a]
				}
			}
		}
		longestIdx, longest := members[0], -1
		for _, idx := range members {
			if l := len([]rune(docs[idx].obs.Content)); l > longest {
				longest = l
				longestIdx = idx
			}
		}
		g := SimilarMemoryGroup{}
		for _, idx := range members {
			sc := memorySimilarity(docs[longestIdx].tokens, docs[idx].tokens)
			if idx != longestIdx && sc < threshold {
				continue
			}
			g.Observations = append(g.Observations, docs[idx].obs)
			if sc > g.Score {
				g.Score = sc
			}
		}
		if len(g.Observations) < 2 {
			continue
		}
		longest = -1
		for _, obs := range g.Observations {
			if l := len([]rune(obs.Content)); l > longest {
				longest = l
				g.SuggestedTarget = obs.ID
			}
		}
		out = append(out, g)
	}
	for a := 0; a < len(out); a++ {
		for b := a + 1; b < len(out); b++ {
			less := out[b].Score > out[a].Score ||
				(out[b].Score == out[a].Score && len(out[b].Observations) > len(out[a].Observations)) ||
				(out[b].Score == out[a].Score && len(out[b].Observations) == len(out[a].Observations) && out[b].Observations[0].ID > out[a].Observations[0].ID)
			if less {
				out[a], out[b] = out[b], out[a]
			}
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func TestSimilarMemoryGroupsMatchesNaiveReference(t *testing.T) {
	s, err := New(FallbackConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreateSession("eq-sess", "eq-proj", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	corpus := []struct{ title, content string }{
		{"short", "ab"},
		{"数据库备份", "数据库迁移前必须执行可逆备份并保留回滚校验文件"},
		{"数据库备份规范", "数据库迁移前必须执行可逆备份并保留回滚校验文件与日志"},
		{"数据库回滚", "数据库迁移前必须执行可逆备份并检查校验文件"},
		{"Gateway lease timeout", "gateway lease expires after idle window and requires rediscovery"},
		{"Gateway lease expiry", "gateway lease expires after idle window and requires operator approval"},
		{"Gateway lease note", "gateway lease expires after idle window"},
		{"SQLite WAL mode", "SQLite WAL checkpoint NOOP observes frames without writing"},
		{"SQLite WAL diagnostics", "SQLite WAL checkpoint NOOP observes pending WAL frames without writing"},
		{"Mixed 中文 and English", "RecallDock 检索排序支持 NFKC 与双语 BM25 融合"},
		{"Mixed 中文 English 2", "RecallDock 检索排序支持 NFKC 与双语 BM25 融合打分"},
		{"Unique A", "completely unrelated alpha beta gamma delta epsilon"},
		{"Unique B", "totally different zeta eta theta iota kappa"},
		{"Unique C", "孤立中文文档关于编译器优化与寄存器分配"},
		{"Chain 1", "alpha beta gamma delta"},
		{"Chain 2", "alpha beta gamma epsilon"},
		{"Chain 3", "alpha beta epsilon zeta"},
	}
	for i := 0; i < 40; i++ {
		item := corpus[i%len(corpus)]
		title := item.title
		content := item.content
		if i >= len(corpus) {
			title = fmt.Sprintf("%s v%d", item.title, i)
			content = fmt.Sprintf("%s variant-%d", item.content, i%5)
		}
		if _, err := s.AddObservation(AddObservationParams{
			SessionID: "eq-sess", Project: "eq-proj", Type: "decision",
			Title: title, Content: content,
		}); err != nil {
			t.Fatal(err)
		}
	}
	recent, err := s.RecentObservations("eq-proj", "", 400)
	if err != nil {
		t.Fatal(err)
	}
	for _, threshold := range []float64{0.2, 0.4, 0.5, 0.6, 0.75, 0.9, 0.95} {
		got, err := s.SimilarMemoryGroups("eq-proj", threshold, 50)
		if err != nil {
			t.Fatalf("threshold=%.2f err=%v", threshold, err)
		}
		want := naiveSimilarMemoryGroups(recent, threshold, 50)
		if len(got) != len(want) {
			t.Fatalf("threshold=%.2f len(got)=%d len(want)=%d", threshold, len(got), len(want))
		}
		for i := range want {
			if got[i].SuggestedTarget != want[i].SuggestedTarget || math.Abs(got[i].Score-want[i].Score) > 1e-12 || len(got[i].Observations) != len(want[i].Observations) {
				t.Fatalf("threshold=%.2f group %d mismatch: got=(target=%d score=%g n=%d) want=(target=%d score=%g n=%d)",
					threshold, i, got[i].SuggestedTarget, got[i].Score, len(got[i].Observations),
					want[i].SuggestedTarget, want[i].Score, len(want[i].Observations))
			}
			for j := range want[i].Observations {
				if got[i].Observations[j].ID != want[i].Observations[j].ID {
					t.Fatalf("threshold=%.2f group %d member %d id=%d want %d", threshold, i, j, got[i].Observations[j].ID, want[i].Observations[j].ID)
				}
			}
		}
	}
}
