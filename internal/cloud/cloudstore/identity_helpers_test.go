package cloudstore

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeCreatePrincipalTokenParams(t *testing.T) {
	got, err := normalizeCreatePrincipalTokenParams(CreatePrincipalTokenParams{
		PrincipalID: " principal ", TokenPrefix: " egc_live_abcd ", TokenHash: " hmac:v1:hash ",
		Name: " laptop ", CreatedByPrincipalID: " creator ",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.principalID != "principal" || got.tokenPrefix != "egc_live_abcd" || got.tokenHash != "hmac:v1:hash" || got.name != "laptop" || got.createdByPrincipalID != "creator" {
		t.Fatalf("normalized values = %+v", got)
	}
	withoutCreator, err := normalizeCreatePrincipalTokenParams(CreatePrincipalTokenParams{PrincipalID: "p", TokenPrefix: "x", TokenHash: "h"})
	if err != nil || withoutCreator.createdByPrincipalID != nil {
		t.Fatalf("empty creator = %+v, %v; want nil creator", withoutCreator, err)
	}

	cases := []struct {
		name   string
		params CreatePrincipalTokenParams
	}{
		{name: "principal", params: CreatePrincipalTokenParams{TokenPrefix: "x", TokenHash: "h"}},
		{name: "prefix", params: CreatePrincipalTokenParams{PrincipalID: "p", TokenHash: "h"}},
		{name: "hash", params: CreatePrincipalTokenParams{PrincipalID: "p", TokenPrefix: "x"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := normalizeCreatePrincipalTokenParams(tc.params); err == nil {
				t.Fatal("missing required token field was accepted")
			}
		})
	}
}

func TestSensitiveAuthAuditMetadataRejectsNestedSecrets(t *testing.T) {
	cases := []struct {
		name     string
		metadata map[string]any
	}{
		{name: "top-level raw token", metadata: map[string]any{"raw_token": "secret"}},
		{name: "case-insensitive key", metadata: map[string]any{" Authorization ": "Bearer secret"}},
		{name: "nested map", metadata: map[string]any{"details": map[string]any{"api_secret": "secret"}}},
		{name: "nested slice and array", metadata: map[string]any{"events": []any{[1]any{map[string]any{"token_hash": "hash"}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := rejectSensitiveAuthAuditMetadata(tc.metadata)
			if !errors.Is(err, ErrSensitiveAuditMetadata) {
				t.Fatalf("error = %v, want ErrSensitiveAuditMetadata", err)
			}
		})
	}
}

func TestSensitiveAuthAuditMetadataAllowsPrefixesAndNilValues(t *testing.T) {
	var nilMap map[string]any
	metadata := map[string]any{
		"token_prefix": "egc_live_abcd",
		"reason":       "operator rotation",
		"optional":     nil,
		"nested":       map[int]string{1: "not a string-keyed metadata object"},
		"nil_map":      nilMap,
	}
	if err := rejectSensitiveAuthAuditMetadata(metadata); err != nil {
		t.Fatalf("safe metadata was rejected: %v", err)
	}
}

func TestNullableJSONValidatesAndEncodesMetadata(t *testing.T) {
	if got, err := nullableJSON(nil); err != nil || got != nil {
		t.Fatalf("empty metadata = %#v, %v; want nil", got, err)
	}
	got, err := nullableJSON(map[string]any{"token_prefix": "egc_live_abcd", "attempt": 2})
	encoded, ok := got.([]byte)
	if err != nil || !ok || !strings.Contains(string(encoded), "attempt") {
		t.Fatalf("safe metadata = %#v, %v", got, err)
	}
	if _, err := nullableJSON(map[string]any{"password": "secret"}); !errors.Is(err, ErrSensitiveAuditMetadata) {
		t.Fatalf("sensitive metadata error = %v", err)
	}
	if _, err := nullableJSON(map[string]any{"unsupported": func() {}}); err == nil {
		t.Fatal("unmarshalable metadata must fail")
	}
}

func TestSensitiveAuthAuditKeyClassification(t *testing.T) {
	for _, key := range []string{"token", "authorization_header", "cookie_value", "client_secret", "verifier_hash", "password_hint", "bearer_value"} {
		if !sensitiveAuthAuditKey(key) {
			t.Errorf("sensitive key %q was accepted", key)
		}
	}
	for _, key := range []string{"token_prefix", "action", "project", "reason_code"} {
		if sensitiveAuthAuditKey(key) {
			t.Errorf("non-sensitive key %q was rejected", key)
		}
	}
}
