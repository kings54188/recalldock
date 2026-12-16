// Command guardcanary exercises the real privacy API with synthetic data only.
// Its output never contains probe payloads or transformed payload copies.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"

	"recalldock.local/recalldock/internal/privacy"
)

type probe struct {
	id          string
	payload     string
	rule        string
	disposition privacy.OutboundDisposition
	deny        bool
	maxBytes    int
}

type result struct {
	ID     string   `json:"id"`
	OK     bool     `json:"ok"`
	Rules  []string `json:"rules,omitempty"`
	SHA256 string   `json:"sha256"`
}

func main() {
	// Deliberately constructed at runtime; these values have never been credentials.
	token := "ghp_" + strings.Repeat("GuardSynthetic", 3)
	probes := []probe{
		{id: "clean_control", payload: `{"text":"public example"}`, disposition: privacy.DispositionAllow},
		{id: "email_redacted", payload: `{"email":"canary@example.invalid"}`, rule: "email_address", disposition: privacy.DispositionRedactCopy},
		{id: "protected_path_redacted", payload: `{"path":"/synthetic-guard/private/example.txt"}`, rule: "protected_path_scope", disposition: privacy.DispositionRedactCopy},
		{id: "token_redacted", payload: `{"token":"` + token + `"}`, rule: "github_token", disposition: privacy.DispositionRedactCopy},
		{id: "token_denied", payload: `{"token":"` + token + `"}`, rule: "github_token", disposition: privacy.DispositionDenyOutbound, deny: true},
		{id: "base64_denied", payload: `{"text":"` + base64.StdEncoding.EncodeToString([]byte(token)) + `"}`, rule: "base64_encoded_secret", disposition: privacy.DispositionDenyOutbound, deny: true},
		{id: "split_json_denied", payload: `["ghp_","` + strings.Repeat("GuardSynthetic", 3) + `"]`, rule: "cross_field_split_secret", disposition: privacy.DispositionDenyOutbound, deny: true},
		// Invalid JSON intentionally exercises the documented text-protection fallback.
		{id: "invalid_json_token_denied", payload: `{"token":"` + token, rule: "github_token", disposition: privacy.DispositionDenyOutbound, deny: true},
		{id: "over_budget_quarantined", payload: strings.Repeat("x", 65), disposition: privacy.DispositionQuarantineHighRisk, maxBytes: 64},
	}
	results := make([]result, 0, len(probes))
	ok := true
	for _, p := range probes {
		vault := privacy.NewSessionVault(0, 0, nil, nil)
		r := privacy.InspectAndProtectJSONCopy(context.Background(), privacy.ActorAI, []byte(p.payload), vault, privacy.OutboundConfig{
			DenyOnSecret: p.deny,
			ScanOpts:     privacy.ScanOptions{ProtectedPaths: []string{"/synthetic-guard/private"}, MaxInspectBytes: p.maxBytes},
		})
		passed := r.Disposition == p.disposition
		if p.rule != "" {
			found := false
			for _, rule := range r.RuleHits {
				found = found || rule == p.rule
			}
			passed = passed && found
		}
		if p.disposition == privacy.DispositionRedactCopy {
			passed = passed && len(r.PayloadCopy) > 0 && !bytes.Equal(r.PayloadCopy, []byte(p.payload)) && json.Valid(r.PayloadCopy)
			var leaves any
			_ = json.Unmarshal([]byte(p.payload), &leaves)
			for _, value := range leaves.(map[string]any) {
				passed = passed && !bytes.Contains(r.PayloadCopy, []byte(value.(string)))
			}
		}
		if p.disposition == privacy.DispositionDenyOutbound || p.disposition == privacy.DispositionQuarantineHighRisk {
			passed = passed && len(r.PayloadCopy) == 0
		}
		sum := sha256.Sum256([]byte(p.payload))
		results = append(results, result{ID: p.id, OK: passed, Rules: r.RuleHits, SHA256: hex.EncodeToString(sum[:])})
		ok = ok && passed
	}
	_ = json.NewEncoder(os.Stdout).Encode(struct {
		OK     bool     `json:"ok"`
		Probes []result `json:"probes"`
	}{ok, results})
	if !ok {
		os.Exit(1)
	}
}
