package store

// Pure query preparation and result ordering. Search execution stays in search.go.

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

func hasLiteralSearchTerms(query string) bool {
	effective := query
	if pos, _, hasNOT := splitExplicitNOTClauses(query); hasNOT {
		effective = pos
	}
	terms, _ := literalQueryTerms(effective)
	return len(terms) > 0
}

func searchRecencyLess(a, b SearchResult) bool {
	if a.Pinned != b.Pinned {
		return a.Pinned
	}
	if derefString(a.LastRecallAt) != derefString(b.LastRecallAt) {
		return derefString(a.LastRecallAt) > derefString(b.LastRecallAt)
	}
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt > b.CreatedAt
	}
	return a.ID > b.ID
}

func orderSearchResultsByRecall(results []SearchResult) {
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].Rank != results[j].Rank {
			return results[i].Rank < results[j].Rank
		}
		return searchRecencyLess(results[i], results[j])
	})
}

func memoryClassProfileClause(profile, column string) string {
	switch profile {
	case SearchProfileSemantic:
		return " AND " + column + " IN ('user', 'agent', 'project')"
	case SearchProfileOperational:
		return " AND " + column + " = 'operational'"
	default:
		return ""
	}
}

// sanitizeFTS wraps each word in quotes so FTS5 doesn't choke on special chars.
// "fix auth bug" → `"fix" "auth" "bug"`
func sanitizeFTS(query string) string {
	return literalFTSQuery(query, " ")
}

// splitExplicitORClauses splits a non-raw query on standalone uppercase `OR`
// tokens separating non-empty clauses (e.g. `PostgreSQL OR RS256` or
// `连接池 OR 令牌`). Lowercase `or` stays an ordinary English stop word, and
// dangling/adjacent `OR` tokens fall back to ordinary literal search.
func splitExplicitORClauses(query string) ([]string, bool) {
	fields := strings.Fields(query)
	if len(fields) < 3 {
		return nil, false
	}
	var clauses []string
	var cur []string
	sawOR := false
	for _, f := range fields {
		if f == "OR" {
			if len(cur) == 0 {
				return nil, false
			}
			clauses = append(clauses, strings.Join(cur, " "))
			cur = nil
			sawOR = true
			continue
		}
		cur = append(cur, f)
	}
	if !sawOR || len(cur) == 0 {
		return nil, false
	}
	clauses = append(clauses, strings.Join(cur, " "))
	return clauses, true
}

func sanitizeFTSWithExplicitOR(query string) string {
	clauses, ok := splitExplicitORClauses(query)
	if !ok {
		return sanitizeFTS(query)
	}
	parts := make([]string, 0, len(clauses))
	for _, clause := range clauses {
		q := sanitizeFTS(clause)
		if q == "" {
			continue
		}
		parts = append(parts, "("+q+")")
	}
	if len(parts) == 0 {
		return sanitizeFTS(query)
	}
	return strings.Join(parts, " OR ")
}

// splitExplicitNOTClauses splits a non-raw query on standalone uppercase `NOT`
// tokens separating non-empty clauses (e.g. `PostgreSQL NOT RS256` or
// `连接池 NOT 令牌`). Lowercase `not` stays an ordinary literal term, and
// leading/trailing/adjacent `NOT` tokens fall back to ordinary literal search.
func splitExplicitNOTClauses(query string) (string, []string, bool) {
	fields := strings.Fields(query)
	if len(fields) < 3 {
		return "", nil, false
	}
	var clauses []string
	var cur []string
	sawNOT := false
	for _, f := range fields {
		if f == "NOT" {
			if len(cur) == 0 {
				return "", nil, false
			}
			clauses = append(clauses, strings.Join(cur, " "))
			cur = nil
			sawNOT = true
			continue
		}
		cur = append(cur, f)
	}
	if !sawNOT || len(cur) == 0 {
		return "", nil, false
	}
	clauses = append(clauses, strings.Join(cur, " "))
	return clauses[0], clauses[1:], true
}

// splitDefaultSearchClauses separates default-mode OR alternatives and NOT
// exclusions. OR starts a new positive alternative, including when it follows
// a NOT clause, so both "A OR B NOT C" and "A NOT C OR B" preserve A and B
// while excluding C. Plain queries pass through unchanged. An empty clause
// invalidates the whole split so callers can use the original flat query.
func splitDefaultSearchClauses(query string) ([]string, []string, bool) {
	fields := strings.Fields(query)
	var positive, negative []string
	start := 0
	negated := false
	for i := 0; i <= len(fields); i++ {
		if i < len(fields) && fields[i] != "OR" && fields[i] != "NOT" {
			continue
		}
		if i == start {
			return nil, nil, false
		}
		if start == 0 && i == len(fields) {
			return []string{query}, nil, true
		}
		clause := strings.Join(fields[start:i], " ")
		if negated {
			negative = append(negative, clause)
		} else {
			positive = append(positive, clause)
		}
		if i < len(fields) {
			negated = fields[i] == "NOT"
			start = i + 1
		}
	}
	return positive, negative, true
}

func sanitizeFTSPositiveClause(clause, matchMode string) string {
	if matchMode == "any" {
		return sanitizeFTSCandidates(clause)
	}
	if _, hasOR := splitExplicitORClauses(clause); hasOR {
		return sanitizeFTSWithExplicitOR(clause)
	}
	return sanitizeFTS(clause)
}

func sanitizeFTSWithExplicitNOT(query, matchMode string) string {
	pos, negs, ok := splitExplicitNOTClauses(query)
	if !ok {
		return sanitizeFTSPositiveClause(query, matchMode)
	}
	expr := sanitizeFTSPositiveClause(pos, matchMode)
	if expr == "" {
		return ""
	}
	for _, neg := range negs {
		negExpr := sanitizeFTSPositiveClause(neg, "all")
		if negExpr == "" {
			continue
		}
		expr = "(" + expr + ") NOT (" + negExpr + ")"
	}
	return expr
}

func literalFTSQuery(query, separator string) string {
	// FTS5's expression parser treats NUL as an end marker even inside a
	// quoted phrase. Treat it as a token boundary before quoting user text.
	query = strings.ReplaceAll(query, "\x00", " ")
	words := strings.Fields(query)
	kept := make([]string, 0, len(words))
	for _, w := range words {
		w = strings.Trim(NormalizeSearchQuery(w), `"`)
		if w == "" {
			continue
		}
		// Drop English function words before they become required FTS terms.
		// Without this, a natural question is ANDed as every one of its words,
		// so "what is our session token cache ttl" requires "what", "is" and
		// "our" to appear in the stored memory — they never do, and a memory that
		// matches the four content words scores no match at all. The same query
		// written as keywords returns the right result, which is the tell.
		//
		// Only exact lowercase function words are dropped, and only when other
		// content words remain, so a query that is nothing but function words
		// still searches rather than becoming empty.
		if englishStopWords[strings.ToLower(w)] {
			continue
		}
		// FTS5 escapes literal quotes by doubling them inside a phrase.
		kept = append(kept, `"`+strings.ReplaceAll(w, `"`, `""`)+`"`)
	}
	if len(kept) == 0 {
		// Nothing survived: either every word was a function word, or the query was
		// only quotes and punctuation. Fall back to the literal words so a query
		// made entirely of function words still searches, and so quoting-only input
		// keeps its previous behaviour rather than becoming an empty FTS expression
		// (which FTS5 rejects as a syntax error).
		for _, w := range words {
			w = strings.Trim(NormalizeSearchQuery(w), `"`)
			if w == "" {
				continue
			}
			kept = append(kept, `"`+strings.ReplaceAll(w, `"`, `""`)+`"`)
		}
	}
	return strings.Join(kept, separator)
}

// ftsColumnFilterRegex matches explicit SQLite FTS5 column filter syntax such
// as `title:foo` or `{title content}:foo` without matching natural-language
// punctuation like `连接池: pgxpool` or `baz:1`.
var ftsColumnFilterRegex = regexp.MustCompile(`(?:\{[^}]+\}|\b(?:title|content|tool_name|type|project|topic_key)):[^\s]`)

// hasFTSSyntax reports constructs that are FTS5 operators rather than ordinary
// user text. The default path treats them as literal terms; callers must opt
// into raw_fts to execute them.
func hasFTSSyntax(query string) bool {
	if strings.ContainsAny(query, `*^`) {
		return true
	}
	if ftsColumnFilterRegex.MatchString(query) {
		return true
	}
	for _, token := range strings.FieldsFunc(query, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if token == "NEAR" {
			return true
		}
	}
	return false
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func NormalizeSearchQuery(query string) string {
	if isASCII(query) {
		return query
	}
	return norm.NFKC.String(query)
}

func normalizeSearchText(text string) string {
	if isASCII(text) {
		return strings.ToLower(text)
	}
	return strings.ToLower(norm.NFKC.String(text))
}
