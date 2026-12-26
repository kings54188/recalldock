package store

// Pure ranking, lexical scoring and content packing helpers. Database reads,
// recall tracking and time-budget orchestration stay in retrieval.go.

import (
	"encoding/json"
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type fusedSearchCandidate struct {
	result         SearchResult
	score          float64
	flatRank       int
	hierarchyRank  int
	hierarchyScore float64
	nodeOnly       bool
}

func topicKeyExactMatch(topicKey *string, query string) bool {
	if topicKey == nil || *topicKey == "" {
		return false
	}
	if *topicKey == query {
		return true
	}
	return strings.EqualFold(NormalizeSearchQuery(*topicKey), NormalizeSearchQuery(query))
}

func fuseSearchCandidates(query string, flat, hierarchy []SearchResult, hierarchyScores map[int64]float64) []fusedSearchCandidate {
	byID := make(map[int64]*fusedSearchCandidate, len(flat)+len(hierarchy))
	maxRank := 0.0
	for _, result := range flat {
		maxRank = math.Max(maxRank, -result.Rank)
	}
	maxNodeScore := 0.0
	for _, score := range hierarchyScores {
		maxNodeScore = math.Max(maxNodeScore, score)
	}
	for index, result := range flat {
		if topicKeyExactMatch(result.TopicKey, query) {
			result.ScoreSource = "topic_key_exact"
		} else if result.ScoreSource == "" {
			result.ScoreSource = "fts5_bm25"
		}
		score := 0.5
		if maxRank > 0 {
			score += 0.5 * math.Max(0, -result.Rank) / maxRank
		}
		byID[result.ID] = &fusedSearchCandidate{result: result, flatRank: index + 1, score: score}
	}
	var queryTerms []string
	if len(hierarchy) > 0 {
		queryTerms = searchTerms(query)
	}
	for index, result := range hierarchy {
		coverage, matched := lexicalCoverageTerms(queryTerms, result)
		nodeScore := hierarchyScores[result.ID]
		if maxNodeScore > 0 {
			nodeScore /= maxNodeScore
		}
		if matched == 0 && nodeScore <= 0 {
			continue
		}
		candidate, ok := byID[result.ID]
		if !ok {
			score := 0.25 * coverage
			if matched == 0 {
				score = 0.1 * nodeScore
			}
			candidate = &fusedSearchCandidate{result: result, score: score, nodeOnly: matched == 0}
			byID[result.ID] = candidate
		}
		candidate.hierarchyRank = index + 1
		candidate.hierarchyScore = nodeScore
	}
	result := make([]fusedSearchCandidate, 0, len(byID))
	for _, candidate := range byID {
		candidate.result.Score = candidate.score
		if candidate.flatRank > 0 && candidate.result.ScoreSource == "fts5_bm25" {
			rank := candidate.result.Rank
			candidate.result.RawBM25 = &rank
		}
		switch {
		case candidate.flatRank > 0:
			candidate.result.SelectionReason = "flat"
			if candidate.hierarchyRank > 0 {
				candidate.result.SelectionReason = "flat_and_hierarchy"
			}
		case candidate.nodeOnly:
			candidate.result.ScoreSource = "node_match"
			candidate.result.SelectionReason = "hierarchy"
		default:
			candidate.result.ScoreSource = "hierarchy_keyword_coverage"
			candidate.result.SelectionReason = "hierarchy"
		}
		result = append(result, *candidate)
	}
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].score != result[j].score {
			return result[i].score > result[j].score
		}
		return searchRecencyLess(result[i].result, result[j].result)
	})
	return result
}

func lexicalCoverage(query string, result SearchResult) (float64, int) {
	return lexicalCoverageTerms(searchTerms(query), result)
}

func lexicalCoverageTerms(terms []string, result SearchResult) (float64, int) {
	if len(terms) == 0 {
		return 0, 0
	}
	text := normalizeSearchText(result.Title + "\n" + result.Content + "\n" +
		result.Abstract + "\n" + result.Overview + "\n" + derefString(result.TopicKey))
	matched := 0
	for _, term := range terms {
		if containsNormalizedSearchTerm(text, term) {
			matched++
			continue
		}
		if containsCJK(term) {
			runes := []rune(term)
			if len(runes) >= 3 {
				for i := 0; i+3 <= len(runes); i++ {
					if strings.Contains(text, string(runes[i:i+3])) {
						matched++
						break
					}
				}
			}
		}
	}
	return float64(matched) / float64(len(terms)), matched
}

func countHierarchyOnly(flat, hierarchy []SearchResult) int {
	seen := make(map[int64]bool, len(flat))
	for _, result := range flat {
		seen[result.ID] = true
	}
	added := 0
	for _, result := range hierarchy {
		if !seen[result.ID] {
			added++
			seen[result.ID] = true
		}
	}
	return added
}

func smallestCandidateTokens(candidates []fusedSearchCandidate, detail string) int {
	smallest := 0
	for _, candidate := range candidates {
		result := candidate.result
		result.SelectedDetail = detail
		result.SelectedContent = searchDetailContent(result.Observation, detail)
		estimated := estimateSearchResultTokens(result)
		if smallest == 0 || estimated < smallest {
			smallest = estimated
		}
	}
	return smallest
}

func estimateSearchResultTokens(result SearchResult) int {
	raw, _ := json.Marshal(result)
	return EstimateReadTokens(string(raw))
}

func packSearchCandidates(candidates []fusedSearchCandidate, limit int, detail string, tokenBudget int, trace []SearchTraceEntry) ([]SearchResult, int, bool, []SearchTraceEntry) {
	results := make([]SearchResult, 0, limit)
	used := 0
	truncated := false
	for _, candidate := range candidates {
		if len(results) >= limit {
			truncated = true
			trace = append(trace, SearchTraceEntry{Stage: "budget", CandidateID: candidate.result.ID, Path: candidate.result.MemoryPath, Score: candidate.score, Reason: "result_limit"})
			continue
		}
		result := candidate.result
		result.SelectedDetail = detail
		result.SelectedContent = searchDetailContent(result.Observation, detail)
		estimated := estimateSearchResultTokens(result)
		if tokenBudget > 0 && used+estimated > tokenBudget && detail == SearchDetailL1 {
			result.DetailDowngraded = &SearchDowngrade{Requested: detail, Applied: SearchDetailL0, Reason: "budget"}
			truncated = true
			trace = append(trace, SearchTraceEntry{Stage: "budget", CandidateID: result.ID, Reason: "detail_downgraded"})
			result.SelectedDetail = SearchDetailL0
			result.SelectedContent = searchDetailContent(result.Observation, SearchDetailL0)
			estimated = estimateSearchResultTokens(result)
		}
		if tokenBudget > 0 && used+estimated > tokenBudget {
			truncated = true
			trace = append(trace, SearchTraceEntry{Stage: "budget", CandidateID: result.ID, Path: result.MemoryPath, Score: candidate.score, Reason: "token_budget"})
			continue
		}
		result.EstimatedTokens = estimated
		results = append(results, result)
		used += estimated
		trace = append(trace, SearchTraceEntry{Stage: "budget", CandidateID: result.ID, Path: result.MemoryPath, Score: candidate.score, Reason: "selected_" + result.SelectedDetail, Selected: true})
	}
	return results, used, truncated, trace
}

func searchDetailContent(observation Observation, detail string) string {
	switch detail {
	case SearchDetailL0:
		return observation.EffectiveAbstract()
	case SearchDetailL1:
		return "Abstract: " + observation.EffectiveAbstract() + "\nOverview: " + observation.EffectiveOverview(2000)
	default:
		return observation.Content
	}
}

// EstimateTokens exposes the conservative estimator used by bounded context and
// search responses, so host injectors can enforce the same budget.
func EstimateTokens(values ...string) int {
	return estimateSearchTokens(values...)
}

func estimateSearchTokens(values ...string) int {
	ascii := 0
	nonASCII := 0
	for _, value := range values {
		for _, r := range value {
			if r <= unicode.MaxASCII {
				ascii++
			} else {
				nonASCII++
			}
		}
	}
	return 12 + int(math.Ceil(float64(ascii)/4.0)) + nonASCII
}

func isSearchTokenSep(r rune) bool {
	if r < utf8.RuneSelf {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	}
	return isCJKRune(r) || (!unicode.IsLetter(r) && !unicode.IsDigit(r))
}

// containsSearchTerm keeps ASCII matches on token boundaries. Without this,
// "test" matches "attested" inside a node overview and pulls in unrelated
// descendants.
func containsSearchTerm(text, term string) bool {
	term = normalizeSearchText(strings.TrimSpace(term))
	return containsNormalizedSearchTerm(text, term)
}

func containsNormalizedSearchTerm(text, term string) bool {
	if term == "" {
		return false
	}
	if containsCJK(term) {
		return strings.Contains(text, term)
	}
	hasASCII := false
	for _, r := range term {
		if r < utf8.RuneSelf {
			hasASCII = true
		}
		if isSearchTokenSep(r) {
			// A term containing a separator can never match a single FieldsFunc token.
			if !hasASCII {
				// Keep scanning to see if term contains any ASCII rune; non-ASCII
				// terms use plain substring matching.
				continue
			}
			return false
		}
	}
	if !hasASCII {
		return strings.Contains(text, term)
	}
	for _, r := range term {
		if isSearchTokenSep(r) {
			return false
		}
	}
	for pos := 0; pos+len(term) <= len(text); {
		rel := strings.Index(text[pos:], term)
		if rel < 0 {
			return false
		}
		start := pos + rel
		end := start + len(term)
		leftOK := start == 0
		if !leftOK {
			prev, _ := utf8.DecodeLastRuneInString(text[:start])
			leftOK = isSearchTokenSep(prev)
		}
		if leftOK {
			if end == len(text) {
				return true
			}
			next, _ := utf8.DecodeRuneInString(text[end:])
			if isSearchTokenSep(next) {
				return true
			}
		}
		pos = end
	}
	return false
}

func searchTerms(query string) []string {
	terms, _ := literalQueryTerms(query)
	return terms
}

func hierarchyNormalizedTextScore(terms []string, path, abstract, overview string) float64 {
	score := 0.0
	for _, term := range terms {
		if containsNormalizedSearchTerm(path, term) {
			score += 3
		}
		if containsNormalizedSearchTerm(abstract, term) {
			score += 2
		}
		if containsNormalizedSearchTerm(overview, term) {
			score++
		}
	}
	return score
}

func pathDepth(path string) int {
	path = strings.Trim(path, "/")
	if path == "" {
		return 0
	}
	return strings.Count(path, "/") + 1
}
