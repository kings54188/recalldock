package privacy

import (
	"context"
	"encoding/base64"
	"errors"
	"math"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type Category string

const (
	CategorySecret        Category = "SECRET"
	CategoryPII           Category = "PII"
	CategoryProtectedPath Category = "PROTECTED_PATH"
	CategoryCustomDict    Category = "CUSTOM_DICT"
)

type Finding struct {
	Category Category `json:"category"`
	RuleID   string   `json:"rule_id"`
	Start    int      `json:"start"`
	End      int      `json:"end"`
	Match    string   `json:"-"` // Never serialized to logs or JSON!
	Encoded  bool     `json:"encoded,omitempty"`
}

type ScanOptions struct {
	MaxInspectBytes    int
	ProtectedPaths     []string
	CustomDict         []string
	AllowPrefixes      []string
	CredentialBoundary bool // Scan verified credential shapes on the live transport.
}

var (
	rePrivateKey = regexp.MustCompile(`(?i)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	reAWSKey     = regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)
	reGitHubTok  = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{22,})\b`)
	reSkToken    = regexp.MustCompile(`\bsk-(?:proj-|ant-|live-)?[A-Za-z0-9_-]{18,}\b`)
	reSlackTok   = regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{16,}\b`)
	reBearer     = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{12,}`)
	reURLAuth    = regexp.MustCompile(`(?i)\bhttps?://[^/\s:@]+:[^@\s/]{4,}@[^\s"']+`)
	reJWT        = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)
	reKVSecret   = regexp.MustCompile(`(?i)(?:(?:[a-z0-9]+[_-])*(?:api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|password|passwd|secret[_-]?key)|(?:密钥|令牌|密码|口令))\s*[:：=]\s*["']?[A-Za-z0-9._~+/=-]{8,}["']?`)

	reEmail     = regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,12}\b`)
	reCNMobile  = regexp.MustCompile(`(?i)(?:(?:\b(?:mobile(?:[_ -]?phone)?|phone(?:[_ -]?number)?|tel)\b|手机(?:号码)?|联系电话|电话号码)["']?[ \t]*[:：=][ \t]*["']?(?:\+86[ -]?)?|\+86[ -]?)(1[3-9]\d{9})\b`)
	reCNID18    = regexp.MustCompile(`\b([1-9]\d{5}(?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[0-9Xx])\b`)
	reCardCand  = regexp.MustCompile(`\b(?:\d[ -]*?){13,19}\b`)
	reBase64Seg = regexp.MustCompile(`[A-Za-z0-9+/]{24,}={0,2}`)
	reConcatLit = regexp.MustCompile(`["']\s*\+\s*["']`)
)

var secretPrefilterKeywords = []string{
	"-----begin", "akia", "asia", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_",
	"sk-", "xoxb-", "xoxp-", "xoxa-", "bearer ", "://", "eyj",
	"api_key", "apikey", "api-key", "access_token", "auth_token", "client_secret",
	"password", "passwd", "secret_key", "密钥", "令牌", "密码", "口令",
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	n := float64(len(s))
	h := 0.0
	for _, c := range counts {
		if c > 0 {
			p := float64(c) / n
			h -= p * math.Log2(p)
		}
	}
	return h
}

func validLuhn(raw string) bool {
	var digits []int
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= '0' && c <= '9' {
			digits = append(digits, int(c-'0'))
		} else if c != ' ' && c != '-' {
			return false
		}
	}
	if len(digits) < 13 || len(digits) > 19 {
		return false
	}
	allSame := true
	for i := 1; i < len(digits); i++ {
		if digits[i] != digits[0] {
			allSame = false
			break
		}
	}
	if allSame {
		return false
	}
	sum := 0
	alt := false
	for i := len(digits) - 1; i >= 0; i-- {
		d := digits[i]
		if alt {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		alt = !alt
	}
	return sum%10 == 0
}

var cnIDWeights = [17]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}
var cnIDCheck = [11]byte{'1', '0', 'X', '9', '8', '7', '6', '5', '4', '3', '2'}

func validCNResidentID18(id string) bool {
	if len(id) != 18 {
		return false
	}
	if _, err := time.Parse("20060102", id[6:14]); err != nil {
		return false
	}
	sum := 0
	for i := 0; i < 17; i++ {
		c := id[i]
		if c < '0' || c > '9' {
			return false
		}
		sum += int(c-'0') * cnIDWeights[i]
	}
	last := id[17]
	if last == 'x' {
		last = 'X'
	}
	return last == cnIDCheck[sum%11]
}

func isBinaryOrOpaque(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	if !utf8.Valid(b) {
		return true
	}
	checkLen := len(b)
	if checkLen > 4096 {
		checkLen = 4096
	}
	nulCount := 0
	for i := 0; i < checkLen; i++ {
		if b[i] == 0 {
			nulCount++
		}
	}
	return nulCount > 0
}

// ScanText performs a single-pass prefiltered scan for secrets, structured PII,
// protected paths, custom dictionary terms, and encoded/split secret variants.
func ScanText(ctx context.Context, text string, opts ScanOptions) ([]Finding, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "SCAN_DEADLINE_EXCEEDED", err
	}
	maxBytes := opts.MaxInspectBytes
	if maxBytes <= 0 {
		maxBytes = 512 * 1024
	}
	if len(text) > maxBytes {
		return nil, "PAYLOAD_EXCEEDS_INSPECT_BUDGET", errors.New("payload exceeds inspectable size budget")
	}
	if isBinaryOrOpaque([]byte(text)) {
		return nil, "OPAQUE_BINARY_PAYLOAD", errors.New("binary or non-UTF8 payload cannot be inspected reliably by text rules")
	}

	lower := strings.ToLower(text)
	// 1:1 byte-length-preserving ASCII lowercase + backslash-to-slash view so
	// Windows `C:\Users\alice\.ssh\id_rsa` and Unix `/.ssh/id_rsa` match with
	// identical byte offsets and zero UTF-8 multibyte length drift.

	hasAllowedPrefix := func(m string) bool {
		if len(opts.AllowPrefixes) == 0 {
			return false
		}
		trimmed := strings.TrimSpace(m)
		// Strip optional leading Bearer or key= wrapper when checking token prefix
		candidate := trimmed
		if strings.HasPrefix(strings.ToLower(candidate), "bearer ") {
			candidate = strings.TrimSpace(candidate[7:])
		} else if idx := strings.IndexAny(candidate, ":：="); idx >= 0 {
			candidate = strings.Trim(candidate[idx+1:], " \t\"'")
		}
		lc := strings.ToLower(candidate)
		lt := strings.ToLower(trimmed)
		for _, pfx := range opts.AllowPrefixes {
			lp := strings.ToLower(strings.TrimSpace(pfx))
			if lp != "" && (strings.HasPrefix(lc, lp) || strings.HasPrefix(lt, lp)) {
				return true
			}
		}
		return false
	}

	var findings []Finding
	addMatches := func(cat Category, ruleID string, re *regexp.Regexp, validator func(string) bool) {
		for _, loc := range re.FindAllStringIndex(text, -1) {
			m := text[loc[0]:loc[1]]
			if hasAllowedPrefix(m) {
				continue
			}
			if validator != nil && !validator(m) {
				continue
			}
			findings = append(findings, Finding{
				Category: cat,
				RuleID:   ruleID,
				Start:    loc[0],
				End:      loc[1],
				Match:    m,
			})
		}
	}

	// 1. Secret rules gated by single-pass keyword prefilter
	hasSecretKw := false
	for _, kw := range secretPrefilterKeywords {
		if strings.Contains(lower, kw) {
			hasSecretKw = true
			break
		}
	}
	if hasSecretKw {
		addMatches(CategorySecret, "private_key_pem", rePrivateKey, nil)
		addMatches(CategorySecret, "aws_access_key", reAWSKey, nil)
		addMatches(CategorySecret, "github_token", reGitHubTok, nil)
		addMatches(CategorySecret, "sk_api_token", reSkToken, nil)
		addMatches(CategorySecret, "slack_token", reSlackTok, nil)
		addMatches(CategorySecret, "bearer_token", reBearer, nil)
		addMatches(CategorySecret, "url_userinfo_secret", reURLAuth, nil)
		addMatches(CategorySecret, "jwt_token", reJWT, nil)
		if !opts.CredentialBoundary {
			addMatches(CategorySecret, "kv_assigned_secret", reKVSecret, func(m string) bool {
				idx := strings.IndexAny(m, ":：=")
				if idx < 0 {
					return false
				}
				val := strings.Trim(m[idx+1:], " \t\"'")
				return len(val) >= 8 && (shannonEntropy(val) >= 2.8 || strings.HasPrefix(val, "sk-"))
			})
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, "SCAN_DEADLINE_EXCEEDED", err
	}

	if opts.CredentialBoundary {
		return deduplicateOverlaps(findings), "OK", nil
	}

	// 2. Structured PII with checksum verification
	if strings.ContainsRune(text, '@') {
		addMatches(CategoryPII, "email_address", reEmail, nil)
	}
	if strings.ContainsAny(text, "0123456789") {
		addMatches(CategoryPII, "payment_card_luhn", reCardCand, validLuhn)
		addMatches(CategoryPII, "cn_resident_id18", reCNID18, validCNResidentID18)
		for _, sub := range reCNMobile.FindAllStringSubmatchIndex(text, -1) {
			if len(sub) >= 4 && sub[2] >= 0 {
				findings = append(findings, Finding{
					Category: CategoryPII,
					RuleID:   "cn_mobile_phone",
					Start:    sub[2],
					End:      sub[3],
					Match:    text[sub[2]:sub[3]],
				})
			}
		}
	}

	// 3. Protected path prefixes & user dictionary (normalized via ToSlash + ASCII case-fold)
	normSlash := asciiLowerSlash(text)
	allPaths := append([]string{"private-fixtures", "/.ssh/", "/.gnupg/", "/.aws/", "/.recalldock/guards.json"}, opts.ProtectedPaths...)
	for _, pp := range allPaths {
		if pp == "" {
			continue
		}
		lpp := asciiLowerSlash(filepath.ToSlash(pp))
		searchFrom := 0
		for {
			idx := strings.Index(normSlash[searchFrom:], lpp)
			if idx < 0 {
				break
			}
			absIdx := searchFrom + idx
			// Expand to surrounding path token boundaries
			start := absIdx
			for start > 0 && !unicode.IsSpace(rune(text[start-1])) && !strings.ContainsRune(`"'<>{}[](),;`, rune(text[start-1])) {
				start--
			}
			end := absIdx + len(lpp)
			for end < len(text) && !unicode.IsSpace(rune(text[end])) && !strings.ContainsRune(`"'<>{}[](),;`, rune(text[end])) {
				end++
			}
			findings = append(findings, Finding{
				Category: CategoryProtectedPath,
				RuleID:   "protected_path_scope",
				Start:    start,
				End:      end,
				Match:    text[start:end],
			})
			searchFrom = end
		}
	}

	for _, term := range opts.CustomDict {
		if term == "" {
			continue
		}
		lt := strings.ToLower(term)
		searchFrom := 0
		for {
			idx := strings.Index(lower[searchFrom:], lt)
			if idx < 0 {
				break
			}
			s := searchFrom + idx
			e := s + len(term)
			findings = append(findings, Finding{
				Category: CategoryCustomDict,
				RuleID:   "custom_dictionary",
				Start:    s,
				End:      e,
				Match:    text[s:e],
			})
			searchFrom = e
		}
	}

	// 4. Encoded (URL / Base64) & trivial string-concatenation split secret detection (§3.3)
	if strings.ContainsRune(text, '%') {
		if unesc, uerr := url.QueryUnescape(text); uerr == nil && unesc != text {
			if containsRawSecret(unesc) {
				findings = append(findings, Finding{
					Category: CategorySecret,
					RuleID:   "url_encoded_secret",
					Start:    0,
					End:      len(text),
					Match:    text,
					Encoded:  true,
				})
			}
		}
	}
	for _, loc := range reBase64Seg.FindAllStringIndex(text, 32) {
		seg := text[loc[0]:loc[1]]
		if dec, berr := base64.StdEncoding.DecodeString(seg); berr == nil && utf8.Valid(dec) {
			if containsRawSecret(string(dec)) {
				findings = append(findings, Finding{
					Category: CategorySecret,
					RuleID:   "base64_encoded_secret",
					Start:    loc[0],
					End:      loc[1],
					Match:    seg,
					Encoded:  true,
				})
			}
		}
	}
	if strings.Contains(text, "+") {
		deconcat := reConcatLit.ReplaceAllString(text, "")
		if deconcat != text && containsRawSecret(deconcat) && !containsRawSecret(text) {
			findings = append(findings, Finding{
				Category: CategorySecret,
				RuleID:   "split_concat_secret",
				Start:    0,
				End:      len(text),
				Match:    text,
				Encoded:  true,
			})
		}
	}

	return deduplicateOverlaps(findings), "OK", nil
}

func containsRawSecret(s string) bool {
	return rePrivateKey.MatchString(s) || reAWSKey.MatchString(s) || reGitHubTok.MatchString(s) ||
		reSkToken.MatchString(s) || reSlackTok.MatchString(s) || reBearer.MatchString(s) ||
		reURLAuth.MatchString(s) || reJWT.MatchString(s) || reKVSecret.MatchString(s)
}

func deduplicateOverlaps(in []Finding) []Finding {
	if len(in) <= 1 {
		return in
	}
	// Simple insertion sort by Start ASC, length DESC
	items := append([]Finding(nil), in...)
	for i := 1; i < len(items); i++ {
		cur := items[i]
		j := i - 1
		for j >= 0 && (items[j].Start > cur.Start || (items[j].Start == cur.Start && (items[j].End-items[j].Start) < (cur.End-cur.Start))) {
			items[j+1] = items[j]
			j--
		}
		items[j+1] = cur
	}
	out := []Finding{items[0]}
	for i := 1; i < len(items); i++ {
		prev := out[len(out)-1]
		if items[i].Start < prev.End {
			// Prefer SECRET over PII if overlapping
			if items[i].Category == CategorySecret && prev.Category != CategorySecret {
				out[len(out)-1] = items[i]
			}
			continue
		}
		out = append(out, items[i])
	}
	return out
}

func asciiLowerSlash(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c == '\\' {
			b[i] = '/'
		} else if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// MatchAllowlistPath checks whether targetPath matches any configured allowlist
// pattern (such as `testdata/**` or `**/*_test.go`), unifying `\` and `/` via
// filepath.ToSlash and case-normalizing across platforms. Never matches guards.json.
func MatchAllowlistPath(targetPath, workspaceRoot string, patterns []string) bool {
	tp := strings.TrimSpace(targetPath)
	if tp == "" || len(patterns) == 0 {
		return false
	}
	normFull := strings.ToLower(strings.ReplaceAll(filepath.ToSlash(filepath.Clean(tp)), "\\", "/"))
	if strings.HasSuffix(normFull, "/guards.json") || normFull == "guards.json" {
		return false
	}
	normRel := strings.TrimPrefix(normFull, "/")
	if workspaceRoot != "" {
		normRoot := strings.TrimSuffix(strings.ToLower(strings.ReplaceAll(filepath.ToSlash(filepath.Clean(workspaceRoot)), "\\", "/")), "/")
		if normRoot != "" && strings.HasPrefix(normFull, normRoot+"/") {
			normRel = strings.TrimPrefix(normFull, normRoot+"/")
		}
	}
	baseName := path.Base(normFull)

	for _, rawPat := range patterns {
		pat := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(filepath.ToSlash(rawPat), "\\", "/")))
		if pat == "" {
			continue
		}
		// 1. Prefix directory glob: e.g. "testdata/**"
		if strings.HasSuffix(pat, "/**") {
			dirPfx := strings.TrimSuffix(pat, "/**")
			if normRel == dirPfx || strings.HasPrefix(normRel, dirPfx+"/") ||
				strings.Contains("/"+normFull+"/", "/"+dirPfx+"/") {
				return true
			}
			continue
		}
		// 2. Recursive basename glob: e.g. "**/*_test.go"
		if strings.HasPrefix(pat, "**/") {
			subPat := strings.TrimPrefix(pat, "**/")
			if ok, _ := path.Match(subPat, baseName); ok {
				return true
			}
			if ok, _ := path.Match(subPat, normRel); ok {
				return true
			}
			continue
		}
		// 3. Direct basename or relative path glob: e.g. "*_test.go"
		if !strings.Contains(pat, "/") {
			if ok, _ := path.Match(pat, baseName); ok {
				return true
			}
		}
		if ok, _ := path.Match(pat, normRel); ok {
			return true
		}
		if ok, _ := path.Match(pat, normFull); ok {
			return true
		}
	}
	return false
}
