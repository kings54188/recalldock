package store

import (
	"errors"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

var errProjectRequired = errors.New("explicit project required for similarity scan")

// SimilarMemoryGroup is a read-only consolidation hint. It never changes
// knowledge; the operator chooses a target and runs memory consolidate.
type SimilarMemoryGroup struct {
	Observations    []Observation
	Score           float64
	SuggestedTarget int64
}

type similarityDoc struct {
	observation Observation
	tokens      []uint32
	contentLen  int
}

// SimilarMemoryGroups clusters active observations in one project by lexical
// overlap (CJK bigrams + Latin words). It is a bounded, deterministic hint,
// not a semantic model: the operator still decides what to merge.
func (s *Store) SimilarMemoryGroups(project string, threshold float64, limit int) ([]SimilarMemoryGroup, error) {
	project, _ = NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return nil, errProjectRequired
	}
	if math.IsNaN(threshold) || threshold <= 0 || threshold >= 1 {
		threshold = 0.6
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	recent, err := s.RecentObservations(project, "", 400)
	if err != nil {
		return nil, err
	}

	docs, df := buildSimilarityDocs(recent)
	if len(docs) < 2 {
		return []SimilarMemoryGroup{}, nil
	}

	// Remap token IDs into ascending document-frequency order via O(V + N)
	// counting sort so rarest tokens have the smallest IDs.
	remap, sharedCount := remapTokensByDF(df, len(docs))
	for i := range docs {
		toks := docs[i].tokens
		for j, id := range toks {
			toks[j] = remap[id]
		}
		slices.Sort(toks)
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
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[rb] = ra
		}
	}

	// Process documents by ascending token count using exact AllPairs prefix
	// filtering: for |a| <= |b|, score(a, b) <= inter/|a|, so any qualifying
	// pair must share at least one token in a's prefix of size |a|-req+1.
	// Tokens with df == 1 occupy IDs [0, numTokens-sharedCount) and can never
	// match another document, so only IDs >= firstShared need posting lists.
	firstShared := uint32(len(df) - sharedCount)
	order := make([]int, len(docs))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		li, lj := len(docs[order[i]].tokens), len(docs[order[j]].tokens)
		if li != lj {
			return li < lj
		}
		return order[i] < order[j]
	})

	postings := make([][]int, sharedCount)
	candEpoch := make([]uint32, len(docs))
	candList := make([]int, 0, 32)
	var epoch uint32

	for _, b := range order {
		toksB := docs[b].tokens
		epoch++
		candList = candList[:0]
		for _, tok := range toksB {
			if tok < firstShared {
				continue
			}
			for _, a := range postings[tok-firstShared] {
				if candEpoch[a] == epoch {
					continue
				}
				candEpoch[a] = epoch
				candList = append(candList, a)
			}
		}
		for _, a := range candList {
			if find(a) == find(b) {
				continue
			}
			inter := sortedIntersectCount(docs[a].tokens, toksB)
			if similarityFromCounts(inter, len(docs[a].tokens), len(toksB)) >= threshold {
				union(a, b)
			}
		}

		// Index b's prefix for subsequent documents with |c| >= |b|.
		req := int(math.Floor(threshold * float64(len(toksB))))
		if req < 1 {
			req = 1
		}
		prefixLen := len(toksB) - req + 1
		if prefixLen > len(toksB) {
			prefixLen = len(toksB)
		}
		for _, tok := range toksB[:prefixLen] {
			if tok < firstShared {
				continue
			}
			idx := tok - firstShared
			postings[idx] = append(postings[idx], b)
		}
	}

	groups := make(map[int][]int)
	for i := range docs {
		root := find(i)
		groups[root] = append(groups[root], i)
	}
	out := make([]SimilarMemoryGroup, 0, len(groups))
	for _, members := range groups {
		if len(members) < 2 {
			continue
		}
		sort.Ints(members)
		group := SimilarMemoryGroup{Score: 0}
		longestIndex := members[0]
		longest := -1
		for _, index := range members {
			if docs[index].contentLen > longest {
				longest = docs[index].contentLen
				longestIndex = index
			}
		}
		group.Observations = make([]Observation, 0, len(members))
		for _, index := range members {
			var score float64
			if index == longestIndex {
				score = 1.0
			} else {
				inter := sortedIntersectCount(docs[longestIndex].tokens, docs[index].tokens)
				score = similarityFromCounts(inter, len(docs[longestIndex].tokens), len(docs[index].tokens))
				if score < threshold {
					continue
				}
			}
			group.Observations = append(group.Observations, docs[index].observation)
			if score > group.Score {
				group.Score = score
			}
		}
		if len(group.Observations) < 2 {
			continue
		}
		// Suggest the longest body as the seed for a refined target.
		longest = -1
		for _, observation := range group.Observations {
			if length := utf8.RuneCountInString(observation.Content); length > longest {
				longest = length
				group.SuggestedTarget = observation.ID
			}
		}
		out = append(out, group)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if len(out[i].Observations) != len(out[j].Observations) {
			return len(out[i].Observations) > len(out[j].Observations)
		}
		// RecentObservations is newest-first, so the first member is a stable
		// representative for breaking otherwise identical group ties.
		return out[i].Observations[0].ID > out[j].Observations[0].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func buildSimilarityDocs(recent []Observation) ([]similarityDoc, []uint32) {
	docs := make([]similarityDoc, 0, len(recent))
	intern := make(map[string]uint32, len(recent)*16)
	df := make([]uint32, 0, len(recent)*16)
	seenEpoch := make([]uint32, 0, len(recent)*16)
	var epoch uint32

	for _, observation := range recent {
		if observation.State() != ObservationStateActive {
			continue
		}
		epoch++
		toks := make([]uint32, 0, 32)
		addToken := func(tok string) {
			id, ok := intern[tok]
			if !ok {
				id = uint32(len(df))
				intern[tok] = id
				df = append(df, 0)
				seenEpoch = append(seenEpoch, 0)
			}
			if seenEpoch[id] == epoch {
				return
			}
			seenEpoch[id] = epoch
			df[id]++
			toks = append(toks, id)
		}
		// Tokenize the three fields separately (matches joining with " " since
		// space always flushes words and Han runs) without allocating a joined string.
		scanSimilarityTokens(observation.Title, addToken)
		scanSimilarityTokens(observation.EffectiveAbstract(), addToken)
		scanSimilarityTokens(observation.Content, addToken)
		if len(toks) < 3 {
			// Undo df increments for discarded short docs.
			for _, id := range toks {
				df[id]--
			}
			continue
		}
		docs = append(docs, similarityDoc{
			observation: observation,
			tokens:      toks,
			contentLen:  utf8.RuneCountInString(observation.Content),
		})
	}
	return docs, df
}

func remapTokensByDF(df []uint32, maxDocs int) (remap []uint32, sharedCount int) {
	counts := make([]uint32, maxDocs+2)
	for _, f := range df {
		if int(f) > maxDocs {
			f = uint32(maxDocs)
		}
		counts[f]++
		if f >= 2 {
			sharedCount++
		}
	}
	offsets := make([]uint32, maxDocs+2)
	var sum uint32
	for i := range counts {
		offsets[i] = sum
		sum += counts[i]
	}
	remap = make([]uint32, len(df))
	for id, f := range df {
		if int(f) > maxDocs {
			f = uint32(maxDocs)
		}
		remap[id] = offsets[f]
		offsets[f]++
	}
	return remap, sharedCount
}

func sortedIntersectCount(a, b []uint32) int {
	i, j, inter := 0, 0, 0
	for i < len(a) && j < len(b) {
		va, vb := a[i], b[j]
		if va == vb {
			inter++
			i++
			j++
		} else if va < vb {
			i++
		} else {
			j++
		}
	}
	return inter
}

func similarityFromCounts(inter, lenA, lenB int) float64 {
	if inter == 0 || lenA == 0 || lenB == 0 {
		return 0
	}
	smallLen := lenA
	if lenB < smallLen {
		smallLen = lenB
	}
	jaccard := float64(inter) / float64(lenA+lenB-inter)
	containment := float64(inter) / float64(smallLen)
	// Containment catches a short note embedded in a long one; cap it so a
	// generic title cannot match everything.
	score := jaccard
	if containment*0.9 > score {
		score = containment * 0.9
	}
	return score
}

func memorySimilarity(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	small, large := a, b
	if len(b) < len(a) {
		small, large = b, a
	}
	inter := 0
	for token := range small {
		if _, ok := large[token]; ok {
			inter++
		}
	}
	return similarityFromCounts(inter, len(a), len(b))
}

func scanSimilarityTokens(text string, emit func(string)) {
	lower := strings.ToLower(text)
	wordStart := -1
	wordRunes := 0
	prevHanStart := -1

	for i, r := range lower {
		switch {
		case unicode.Is(unicode.Han, r):
			if wordRunes >= 2 {
				emit(lower[wordStart:i])
			}
			wordStart = -1
			wordRunes = 0
			if prevHanStart >= 0 {
				emit(lower[prevHanStart : i+utf8.RuneLen(r)])
			}
			prevHanStart = i
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			prevHanStart = -1
			if wordStart < 0 {
				wordStart = i
			}
			wordRunes++
		default:
			if wordRunes >= 2 {
				emit(lower[wordStart:i])
			}
			wordStart = -1
			wordRunes = 0
			prevHanStart = -1
		}
	}
	if wordRunes >= 2 {
		emit(lower[wordStart:])
	}
}

func similarityTokens(text string) map[string]struct{} {
	tokens := make(map[string]struct{}, 16)
	scanSimilarityTokens(text, func(tok string) {
		tokens[tok] = struct{}{}
	})
	return tokens
}
