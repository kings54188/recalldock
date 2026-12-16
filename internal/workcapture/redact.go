package workcapture

import (
	"context"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"recalldock.local/recalldock/internal/memorypolicy"
	"recalldock.local/recalldock/internal/privacy"
)

const (
	redactedToken         = "<RD_REDACTED>"
	redactedSensitivePath = "[REDACTED_SENSITIVE_PATH]"
)

var (
	rePrivateBlock    = regexp.MustCompile(`(?is)<private>.*?</private>`)
	rePrivateTag      = regexp.MustCompile(`(?i)</?private>`)
	reResidualKV      = regexp.MustCompile(`(?i)\b((?:[a-z0-9]+[_-])*(?:api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|password|passwd|secret[_-]?key|token))\s*([:=])\s*["']?[^\s"';,]+["']?`)
	reResidualCJKSec  = regexp.MustCompile(`(密码|密钥|令牌|口令)\s*([:：=])\s*[^\s,，。;；]+`)
	reSSHUserHost     = regexp.MustCompile(`\b[A-Za-z0-9._-]+@(?:[0-9]{1,3}(?:\.[0-9]{1,3}){3}|[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+)(?::[^\s"']*)?`)
	reSSHIdentityFlag = regexp.MustCompile(`(?i)(\bssh(?:\s+[^\n]*?)?\s+-i\s+)([^\s"']+)`)
	reIPv4            = regexp.MustCompile(`\b(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\b`)
	reEnvPathToken    = regexp.MustCompile(`(?i)(?:^|[\s"'=(:/\\])(?:\.env(?:\.[A-Za-z0-9._-]+)?|id_rsa(?:\.pub)?|id_ed25519(?:\.pub)?|authorized_keys|known_hosts|\.credentials(?:\.[A-Za-z0-9]+)?)(?:$|[\s"'),;:])`)
)

// IsSensitivePath reports whether a file path targets credentials, keys,
// dotenv files, SSH/GPG/AWS directories, or RecallDock private fixtures.
func IsSensitivePath(rawPath string) bool {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return false
	}
	norm := strings.ToLower(strings.ReplaceAll(filepath.ToSlash(filepath.Clean(p)), "\\", "/"))
	base := path.Base(norm)

	// Dotenv files (.env, .env.local, .env.production, etc.), allowing .env.example/.env.sample/.env.template
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		if base != ".env.example" && base != ".env.sample" && base != ".env.template" {
			return true
		}
	}
	// Specific sensitive filenames
	switch base {
	case "id_rsa", "id_rsa.pub", "id_ed25519", "id_ed25519.pub", "id_ecdsa", "id_dsa",
		"authorized_keys", "known_hosts", "credentials", "credentials.json", ".credentials.yaml",
		".credentials.json", ".netrc", ".npmrc", ".pypirc", "guards.json", "secrets.yaml",
		"secrets.yml", "secrets.json", "master.key":
		return true
	}
	// Key / certificate extensions
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx", ".jks", ".kdbx"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	// Sensitive directory segments
	padded := "/" + strings.TrimPrefix(norm, "/") + "/"
	for _, seg := range []string{"/.ssh/", "/.gnupg/", "/.aws/", "/.kube/", "/private-fixtures/", "/.recalldock/guards.json/"} {
		if strings.Contains(padded, seg) {
			return true
		}
	}
	return false
}

// commandTouchesSensitivePath reports whether a shell command references
// dotenv files, SSH keys, or credential directories whose output must be skipped.
func commandTouchesSensitivePath(cmd string) bool {
	lower := strings.ToLower(strings.ReplaceAll(cmd, "\\", "/"))
	for _, marker := range []string{"/.ssh/", "~/.ssh", "/.gnupg/", "/.aws/", ".credentials", "id_rsa", "id_ed25519", "guards.json", "private-fixtures"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return reEnvPathToken.MatchString(cmd)
}

type sanitizer struct {
	ctx           context.Context
	scanOpts      privacy.ScanOptions
	redactedCount int
}

func newSanitizer(ctx context.Context, extra privacy.ScanOptions) *sanitizer {
	opts := extra
	if opts.MaxInspectBytes <= 0 {
		opts.MaxInspectBytes = 256 * 1024
	}
	baseProtected := []string{
		"/.ssh/", "/.gnupg/", "/.aws/", "/.kube/",
		"/.env", ".credentials.yaml", ".credentials.json",
		"private-fixtures", "/.recalldock/guards.json",
	}
	seen := make(map[string]bool, len(baseProtected)+len(opts.ProtectedPaths))
	merged := make([]string, 0, len(baseProtected)+len(opts.ProtectedPaths))
	for _, p := range append(baseProtected, opts.ProtectedPaths...) {
		if p != "" && !seen[p] {
			seen[p] = true
			merged = append(merged, p)
		}
	}
	opts.ProtectedPaths = merged
	return &sanitizer{ctx: ctx, scanOpts: opts}
}

// cleanText applies privacy_guard redaction, control-char stripping, private-tag
// scrubbing, SSH/IP masking, and memorypolicy residual secret checks.
func (s *sanitizer) cleanText(raw string) string {
	if raw == "" {
		return ""
	}
	text := stripUnsafeControls(raw)

	// 1. Strip <private>...</private> blocks before privacy_guard.
	if strings.Contains(strings.ToLower(text), "<private") {
		replaced := rePrivateBlock.ReplaceAllString(text, redactedToken)
		replaced = rePrivateTag.ReplaceAllString(replaced, "")
		if replaced != text {
			s.redactedCount++
			text = replaced
		}
	}

	// 2. Primary exit redaction via RecallDock's existing privacy_guard.
	res := privacy.InspectAndProtectTextCopy(s.ctx, privacy.ActorAI, []byte(text), nil, privacy.OutboundConfig{
		DenyOnSecret: false,
		ScanOpts:     s.scanOpts,
	})
	switch res.Disposition {
	case privacy.DispositionAllow:
		// clean
	case privacy.DispositionRedactCopy:
		text = string(res.PayloadCopy)
		s.redactedCount += max(res.FindingCount, 1)
	default:
		// Fail closed on binary/uninspectable/oversized content.
		s.redactedCount++
		return "[REDACTED:UNINSPECTABLE_CONTENT]"
	}

	// 3. Scrub SSH user@host paths and ssh -i identity paths.
	if next := reSSHIdentityFlag.ReplaceAllString(text, "${1}"+redactedSensitivePath); next != text {
		s.redactedCount++
		text = next
	}
	if next := reSSHUserHost.ReplaceAllStringFunc(text, func(m string) string {
		// Avoid false positives on harmless go module@version or placeholder emails already redacted.
		if strings.Contains(m, "<RD_") {
			return m
		}
		// Require SSH-like user@host:path or user@ip pattern.
		if strings.Contains(m, ":") || reIPv4.MatchString(m) {
			s.redactedCount++
			return "<RD_SSH_REDACTED>"
		}
		return m
	}); next != text {
		text = next
	}

	// 4. Scrub IPv4 addresses (keep loopback 127.0.0.1 and 0.0.0.0 which are local dev noise).
	if next := reIPv4.ReplaceAllStringFunc(text, func(ip string) string {
		if ip == "127.0.0.1" || ip == "0.0.0.0" {
			return ip
		}
		s.redactedCount++
		return "<RD_IP_REDACTED>"
	}); next != text {
		text = next
	}

	// 5. Residual secret sweep aligned with memorypolicy.ContainsSecret (catches low-entropy short passwords/keys).
	if memorypolicy.ContainsSecret(text) {
		next := reResidualKV.ReplaceAllString(text, "${1}${2}"+redactedToken)
		next = reResidualCJKSec.ReplaceAllString(next, "${1}${2}"+redactedToken)
		if next != text {
			s.redactedCount++
			text = next
		}
		if memorypolicy.ContainsSecret(text) {
			s.redactedCount++
			return redactedToken
		}
	}
	return text
}

func (s *sanitizer) cleanPath(rawPath string) (string, bool) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", false
	}
	if IsSensitivePath(p) {
		s.redactedCount++
		return redactedSensitivePath, true
	}
	return s.cleanText(p), false
}

func stripUnsafeControls(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
	}) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
