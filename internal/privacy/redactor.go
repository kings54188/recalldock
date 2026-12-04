package privacy

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	DefaultMaxVaultEntries = 256
	DefaultVaultTTL        = 30 * time.Minute
)

type vaultEntry struct {
	category  Category
	original  string
	expiresAt time.Time
}

// SessionVault generates session-consistent, unforgeable typed placeholders for
// non-secret scoped identifiers while guaranteeing that SECRETS ARE NEVER STORED
// in any model-reversible restoration map (§3.2).
type SessionVault struct {
	mu           sync.Mutex
	hmacKey      [32]byte
	ttl          time.Duration
	maxEntries   int
	tokenToOrig  map[string]vaultEntry
	allowedLocal map[string]bool // "toolName:fieldName"
	allowedRoots []string
}

func NewSessionVault(ttl time.Duration, maxEntries int, allowedLocalToolFields []string, allowedLocalRoots []string) *SessionVault {
	if ttl <= 0 {
		ttl = DefaultVaultTTL
	}
	if maxEntries <= 0 {
		maxEntries = DefaultMaxVaultEntries
	}
	var key [32]byte
	_, _ = rand.Read(key[:])
	allow := make(map[string]bool, len(allowedLocalToolFields))
	for _, tf := range allowedLocalToolFields {
		allow[strings.TrimSpace(tf)] = true
	}
	return &SessionVault{
		hmacKey:      key,
		ttl:          ttl,
		maxEntries:   maxEntries,
		tokenToOrig:  make(map[string]vaultEntry),
		allowedLocal: allow,
		allowedRoots: append([]string(nil), allowedLocalRoots...),
	}
}

func (v *SessionVault) PlaceholderFor(cat Category, raw string) string {
	mac := hmac.New(sha256.New, v.hmacKey[:])
	mac.Write([]byte(string(cat) + "\x00" + raw))
	tag := hex.EncodeToString(mac.Sum(nil)[:6])

	// HARD SECURITY INVARIANT (§3.2): Secrets NEVER enter any reversible map!
	if cat == CategorySecret {
		return fmt.Sprintf("<RD_SECRET_REDACTED_%s>", tag)
	}

	prefix := "PII"
	switch cat {
	case CategoryProtectedPath:
		prefix = "PATH"
	case CategoryCustomDict:
		prefix = "TERM"
	}
	token := fmt.Sprintf("<RD_%s_%s>", prefix, tag)

	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	if len(v.tokenToOrig) >= v.maxEntries {
		for k, ent := range v.tokenToOrig {
			if now.After(ent.expiresAt) {
				delete(v.tokenToOrig, k)
			}
		}
		if len(v.tokenToOrig) >= v.maxEntries {
			for k := range v.tokenToOrig {
				delete(v.tokenToOrig, k)
				break
			}
		}
	}
	v.tokenToOrig[token] = vaultEntry{
		category:  cat,
		original:  raw,
		expiresAt: now.Add(v.ttl),
	}
	return token
}

var placeholderRe = regexp.MustCompile(`<RD_(?:PATH|PII|TERM|SECRET_REDACTED)_[0-9a-f]{12}>`)

// RestoreAuthorizedLocalArg restores non-secret placeholders ONLY for explicitly
// allowlisted local tool fields and re-validates destination/root scope (§3.2).
func (v *SessionVault) RestoreAuthorizedLocalArg(toolName, fieldName, input string, isExternalNetworkDest bool) (string, error) {
	if isExternalNetworkDest {
		return "", ErrDestinationDisallowed
	}
	if !v.allowedLocal[toolName+":"+fieldName] {
		return "", ErrRestoreForbidden
	}
	if strings.Contains(input, "<RD_SECRET_REDACTED_") {
		return "", ErrRestoreForbidden
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()

	var restoreErr error
	restored := placeholderRe.ReplaceAllStringFunc(input, func(tok string) string {
		ent, ok := v.tokenToOrig[tok]
		if !ok || now.After(ent.expiresAt) {
			restoreErr = ErrRestoreForbidden
			return tok
		}
		if ent.category == CategorySecret {
			restoreErr = ErrRestoreForbidden
			return tok
		}
		return ent.original
	})
	if restoreErr != nil {
		return "", restoreErr
	}

	// Post-restoration destination/scope re-validation (normalized with ToSlash + case-fold)
	if len(v.allowedRoots) > 0 && (filepath.IsAbs(restored) || (len(restored) >= 3 && restored[1] == ':')) {
		clean := strings.ToLower(strings.TrimSuffix(strings.ReplaceAll(filepath.ToSlash(filepath.Clean(restored)), "\\", "/"), "/"))
		okRoot := false
		for _, r := range v.allowedRoots {
			cr := strings.ToLower(strings.TrimSuffix(strings.ReplaceAll(filepath.ToSlash(filepath.Clean(r)), "\\", "/"), "/"))
			if clean == cr || strings.HasPrefix(clean, cr+"/") {
				okRoot = true
				break
			}
		}
		if !okRoot {
			return "", ErrDestinationDisallowed
		}
	}
	return restored, nil
}

type OutboundResult struct {
	Disposition  OutboundDisposition `json:"disposition"`
	ReasonCode   string              `json:"reason_code"`
	FindingCount int                 `json:"finding_count"`
	RuleHits     []string            `json:"rule_hits,omitempty"`
	PayloadCopy  []byte              `json:"-"`
}

type OutboundConfig struct {
	DenyOnSecret bool // If true, block instead of redacting secrets
	ScanOpts     ScanOptions
}

// InspectAndProtectJSONCopy inspects a controlled outbound JSON payload without
// mutating originalPayload. For ActorHuman, it bypasses untouched. For ActorAI
// or ActorUnknown on a protected path, it fails closed on uninspectable/oversized
// inputs and performs AST-safe JSON string redaction so JSON syntax never breaks.
func InspectAndProtectJSONCopy(ctx context.Context, actor ActorKind, originalPayload []byte, vault *SessionVault, cfg OutboundConfig) OutboundResult {
	if actor == ActorHuman {
		cp := append([]byte(nil), originalPayload...)
		return OutboundResult{
			Disposition: DispositionBypassHuman,
			ReasonCode:  "HUMAN_INDEPENDENT_OPERATION",
			PayloadCopy: cp,
		}
	}
	// Note (§1): ActorUnknown on a protected AI outbound path CANNOT bypass protection!
	maxBytes := cfg.ScanOpts.MaxInspectBytes
	if maxBytes <= 0 {
		maxBytes = 512 * 1024
	}
	if len(originalPayload) > maxBytes {
		return OutboundResult{
			Disposition: DispositionQuarantineHighRisk,
			ReasonCode:  "PAYLOAD_EXCEEDS_INSPECT_BUDGET",
		}
	}
	if isBinaryOrOpaque(originalPayload) {
		return OutboundResult{
			Disposition: DispositionQuarantineHighRisk,
			ReasonCode:  "OPAQUE_BINARY_PAYLOAD",
		}
	}

	var parsed any
	if err := json.Unmarshal(originalPayload, &parsed); err != nil {
		// Fall back to plain-text copy protection if not JSON
		return InspectAndProtectTextCopy(ctx, actor, originalPayload, vault, cfg)
	}

	// Also check cross-field split secret attacks across serialized string leaves!
	var concatLeaves strings.Builder
	collectStringLeaves(parsed, &concatLeaves)
	if containsRawSecret(concatLeaves.String()) {
		// Check if any single leaf contains it; if NOT, it was split across multiple JSON fields!
		singleHas := false
		checkSingleLeafSecret(parsed, &singleHas)
		if !singleHas {
			return OutboundResult{
				Disposition:  DispositionDenyOutbound,
				ReasonCode:   "CROSS_FIELD_SPLIT_SECRET_BLOCKED",
				FindingCount: 1,
				RuleHits:     []string{"cross_field_split_secret"},
			}
		}
	}

	var ruleHits []string
	totalFindings := 0
	sawSecret := false
	var scanErrReason string
	var scanErr error

	transformed := redactJSONNode(ctx, parsed, vault, cfg.ScanOpts, &totalFindings, &sawSecret, &ruleHits, &scanErrReason, &scanErr)
	if scanErr != nil {
		return OutboundResult{
			Disposition: DispositionQuarantineHighRisk,
			ReasonCode:  scanErrReason,
		}
	}
	if sawSecret && cfg.DenyOnSecret {
		return OutboundResult{
			Disposition:  DispositionDenyOutbound,
			ReasonCode:   "SECRET_OUTBOUND_DENIED",
			FindingCount: totalFindings,
			RuleHits:     ruleHits,
		}
	}
	if totalFindings == 0 {
		return OutboundResult{
			Disposition: DispositionAllow,
			ReasonCode:  "CLEAN_ALLOW",
			PayloadCopy: append([]byte(nil), originalPayload...),
		}
	}
	reencoded, err := json.Marshal(transformed)
	if err != nil {
		return OutboundResult{
			Disposition: DispositionQuarantineHighRisk,
			ReasonCode:  "JSON_REENCODE_FAILED",
		}
	}
	return OutboundResult{
		Disposition:  DispositionRedactCopy,
		ReasonCode:   "REDACTED_SAFE_COPY",
		FindingCount: totalFindings,
		RuleHits:     ruleHits,
		PayloadCopy:  reencoded,
	}
}

func collectStringLeaves(node any, sb *strings.Builder) {
	switch v := node.(type) {
	case string:
		sb.WriteString(v)
	case []any:
		for _, item := range v {
			collectStringLeaves(item, sb)
		}
	case map[string]any:
		// Deterministic key order not required to detect contiguous array/chunk splits,
		// but sort keys for map determinism
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		for i := 1; i < len(keys); i++ {
			cur := keys[i]
			j := i - 1
			for j >= 0 && keys[j] > cur {
				keys[j+1] = keys[j]
				j--
			}
			keys[j+1] = cur
		}
		for _, k := range keys {
			collectStringLeaves(v[k], sb)
		}
	}
}

func checkSingleLeafSecret(node any, found *bool) {
	if *found {
		return
	}
	switch v := node.(type) {
	case string:
		if containsRawSecret(v) {
			*found = true
		}
	case []any:
		for _, item := range v {
			checkSingleLeafSecret(item, found)
		}
	case map[string]any:
		for _, val := range v {
			checkSingleLeafSecret(val, found)
		}
	}
}

func redactJSONNode(ctx context.Context, node any, vault *SessionVault, opts ScanOptions, count *int, sawSecret *bool, hits *[]string, errReason *string, firstErr *error) any {
	if *firstErr != nil {
		return nil
	}
	switch v := node.(type) {
	case string:
		findings, reason, err := ScanText(ctx, v, opts)
		if err != nil {
			*errReason = reason
			*firstErr = err
			return ""
		}
		if len(findings) == 0 {
			return v
		}
		*count += len(findings)
		var b strings.Builder
		last := 0
		for _, f := range findings {
			if f.Category == CategorySecret {
				*sawSecret = true
			}
			*hits = appendUnique(*hits, f.RuleID)
			if f.Start > last {
				b.WriteString(v[last:f.Start])
			}
			if vault != nil {
				b.WriteString(vault.PlaceholderFor(f.Category, v[f.Start:f.End]))
			} else {
				b.WriteString("<RD_REDACTED>")
			}
			last = f.End
		}
		if last < len(v) {
			b.WriteString(v[last:])
		}
		return b.String()

	case []any:
		cp := make([]any, len(v))
		for i, elem := range v {
			cp[i] = redactJSONNode(ctx, elem, vault, opts, count, sawSecret, hits, errReason, firstErr)
		}
		return cp

	case map[string]any:
		cp := make(map[string]any, len(v))
		for k, val := range v {
			cp[k] = redactJSONNode(ctx, val, vault, opts, count, sawSecret, hits, errReason, firstErr)
		}
		return cp

	default:
		return v
	}
}

func InspectAndProtectTextCopy(ctx context.Context, actor ActorKind, originalPayload []byte, vault *SessionVault, cfg OutboundConfig) OutboundResult {
	if actor == ActorHuman {
		return OutboundResult{
			Disposition: DispositionBypassHuman,
			ReasonCode:  "HUMAN_INDEPENDENT_OPERATION",
			PayloadCopy: append([]byte(nil), originalPayload...),
		}
	}
	text := string(originalPayload)
	findings, reason, err := ScanText(ctx, text, cfg.ScanOpts)
	if err != nil {
		return OutboundResult{
			Disposition: DispositionQuarantineHighRisk,
			ReasonCode:  reason,
		}
	}
	if len(findings) == 0 {
		return OutboundResult{
			Disposition: DispositionAllow,
			ReasonCode:  "CLEAN_ALLOW",
			PayloadCopy: append([]byte(nil), originalPayload...),
		}
	}
	var hits []string
	sawSecret := false
	var b strings.Builder
	last := 0
	for _, f := range findings {
		if f.Category == CategorySecret {
			sawSecret = true
		}
		hits = appendUnique(hits, f.RuleID)
		if f.Start > last {
			b.WriteString(text[last:f.Start])
		}
		if vault != nil {
			b.WriteString(vault.PlaceholderFor(f.Category, text[f.Start:f.End]))
		} else {
			b.WriteString("<RD_REDACTED>")
		}
		last = f.End
	}
	if last < len(text) {
		b.WriteString(text[last:])
	}
	if sawSecret && cfg.DenyOnSecret {
		return OutboundResult{
			Disposition:  DispositionDenyOutbound,
			ReasonCode:   "SECRET_OUTBOUND_DENIED",
			FindingCount: len(findings),
			RuleHits:     hits,
		}
	}
	return OutboundResult{
		Disposition:  DispositionRedactCopy,
		ReasonCode:   "REDACTED_SAFE_COPY",
		FindingCount: len(findings),
		RuleHits:     hits,
		PayloadCopy:  []byte(b.String()),
	}
}

func appendUnique(slice []string, item string) []string {
	for _, x := range slice {
		if x == item {
			return slice
		}
	}
	return append(slice, item)
}
