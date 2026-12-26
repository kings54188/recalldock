package store

import (
	"strings"
	"testing"
	"unicode"
)

func referenceContainsSearchTerm(text, term string) bool {
	term = normalizeSearchText(strings.TrimSpace(term))
	if term == "" {
		return false
	}
	if containsCJK(term) {
		return strings.Contains(text, term)
	}
	hasASCII := false
	for _, r := range term {
		if r <= unicode.MaxASCII {
			hasASCII = true
			break
		}
	}
	if !hasASCII {
		return strings.Contains(text, term)
	}
	for _, token := range strings.FieldsFunc(text, func(r rune) bool {
		return isCJKRune(r) || (!unicode.IsLetter(r) && !unicode.IsDigit(r))
	}) {
		if token == term {
			return true
		}
	}
	return false
}

func TestContainsSearchTermMatchesReference(t *testing.T) {
	texts := []string{
		"",
		"test attested testing-test",
		"中文test中文 and test_case/test",
		"café résumé naïve über",
		"pgxpool connection-pool wal_checkpoint",
		"aa aaa aaaa aa",
		"prefix:foo-bar/baz.qux",
	}
	terms := []string{
		"", " ", "test", "attested", "testing", "case", "中文", "中文test",
		"café", "é", "pgxpool", "wal", "foo-bar", "foo", "bar", "aa", "a",
	}
	for _, text := range texts {
		normText := normalizeSearchText(text)
		for _, term := range terms {
			got := containsSearchTerm(normText, term)
			want := referenceContainsSearchTerm(normText, term)
			if got != want {
				t.Fatalf("containsSearchTerm(%q, %q) = %v, want %v", normText, term, got, want)
			}
		}
	}
}
