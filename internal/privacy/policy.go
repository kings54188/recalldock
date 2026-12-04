// Package privacy implements RecallDock's experimental P0 Privacy Guard (A2
// prototype). It enforces two strictly separated policies:
//  1. TrainingAdmissionPolicy: governs local ML feature extraction, calibration,
//     evaluation, and experience generation (private data is NEVER admitted even
//     if offline, redacted, or previously seen by a cloud session).
//  2. OutboundPolicy: governs controlled AI outbound/tool payloads using a
//     single-pass detector, copy-only structure-preserving redaction, irreversible
//     secret scrubbing, bounded session-scoped path pseudonyms, and fail-closed
//     handling of uninspectable/deadline-exceeded protected payloads.
package privacy

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
)

type ActorKind string

const (
	ActorAI      ActorKind = "ai"
	ActorHuman   ActorKind = "human"
	ActorUnknown ActorKind = "unknown"
)

type TrainingDecision string

const (
	TrainingAllowZeroText         TrainingDecision = "ALLOW_ZERO_TEXT_FEATURES"
	TrainingDenyPrivate           TrainingDecision = "DENY_PRIVATE_OR_SENSITIVE"
	TrainingQuarantineUnconfirmed TrainingDecision = "QUARANTINE_UNCONFIRMED"
)

type OutboundDisposition string

const (
	DispositionBypassHuman        OutboundDisposition = "BYPASS_HUMAN_DIRECT_ACTION"
	DispositionAllow              OutboundDisposition = "ALLOW"
	DispositionRedactCopy         OutboundDisposition = "REDACT_COPY"
	DispositionDenyOutbound       OutboundDisposition = "DENY_OUTBOUND"
	DispositionQuarantineHighRisk OutboundDisposition = "QUARANTINE_HIGH_RISK"
)

var (
	ErrRestoreForbidden      = errors.New("placeholder restoration denied for secret or unauthorized tool/field")
	ErrDestinationDisallowed = errors.New("restored value violates destination outbound policy")
)

type TrainingSource struct {
	ScopeID               string
	Path                  string
	ExplicitlyAuthorized  bool
	MarkedPrivate         bool
	ContainsCredentials   bool
	ContainsPersonalPII   bool
	IsOfflineLocal        bool // Must NOT grant training admission for private data!
	AlreadyRedacted       bool // Must NOT grant training admission for private data!
	PreviouslySeenByCloud bool // Must NOT grant training admission for private data!
}

type TrainingVerdict struct {
	Decision   TrainingDecision `json:"decision"`
	ReasonCode string           `json:"reason_code"`
}

var defaultExcludedTrainingPaths = []string{
	"private-fixtures",
	"/.ssh/",
	"/.gnupg/",
	"/.aws/",
	".env",
}

// EvaluateTrainingAdmission enforces §3.2 Policy 1: private/sensitive/excluded
// sources are unconditionally barred from training, calibration, evaluation, or
// experience generation regardless of offline, redaction, or prior cloud exposure.
func EvaluateTrainingAdmission(src TrainingSource, extraExcluded []string) TrainingVerdict {
	if src.MarkedPrivate || src.ContainsCredentials || src.ContainsPersonalPII {
		return TrainingVerdict{
			Decision:   TrainingDenyPrivate,
			ReasonCode: "PRIVATE_OR_CREDENTIAL_SOURCE_FORBIDDEN",
		}
	}
	slashed := strings.ToLower(filepath.ToSlash(src.Path))
	for _, ex := range append(append([]string(nil), defaultExcludedTrainingPaths...), extraExcluded...) {
		if ex != "" && strings.Contains(slashed, strings.ToLower(filepath.ToSlash(ex))) {
			return TrainingVerdict{
				Decision:   TrainingDenyPrivate,
				ReasonCode: "EXCLUDED_PATH_FORBIDDEN",
			}
		}
	}
	if !src.ExplicitlyAuthorized || strings.TrimSpace(src.ScopeID) == "" {
		return TrainingVerdict{
			Decision:   TrainingQuarantineUnconfirmed,
			ReasonCode: "UNCONFIRMED_SOURCE_QUARANTINED",
		}
	}
	return TrainingVerdict{
		Decision:   TrainingAllowZeroText,
		ReasonCode: "AUTHORIZED_ZERO_TEXT_ONLY",
	}
}

type DerivedArtifactRef struct {
	ScopeID       string   `json:"scope_id"`
	FeatureDigest string   `json:"feature_digest"`
	PrototypeIDs  []string `json:"prototype_ids,omitempty"`
	CalibrationID string   `json:"calibration_id,omitempty"`
	ModelVersion  string   `json:"model_version"`
}

// ProvenanceLedger tracks which authorized scopes contributed to which feature
// digests, KNN prototypes, calibration quantiles, and model versions so revoking
// consent deterministically identifies all tainted downstream artifacts (§3.2).
type ProvenanceLedger struct {
	mu      sync.Mutex
	byScope map[string][]DerivedArtifactRef
	revoked map[string]bool
}

func NewProvenanceLedger() *ProvenanceLedger {
	return &ProvenanceLedger{
		byScope: make(map[string][]DerivedArtifactRef),
		revoked: make(map[string]bool),
	}
}

func (l *ProvenanceLedger) Record(ref DerivedArtifactRef) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.byScope[ref.ScopeID] = append(l.byScope[ref.ScopeID], ref)
}

func (l *ProvenanceLedger) RevokeScope(scopeID string) []DerivedArtifactRef {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.revoked[scopeID] = true
	affected := append([]DerivedArtifactRef(nil), l.byScope[scopeID]...)
	return affected
}

func (l *ProvenanceLedger) IsRevoked(scopeID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.revoked[scopeID]
}
