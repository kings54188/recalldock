// Package retry implements RecallDock's N3 safe retry and per-target tripwire
// policy, reusing github.com/cenkalti/backoff/v4 (zero new dependencies).
//
// Core invariant: NEVER retry an operation whose prior outcome might have
// already mutated external/local state unless the operation is explicitly
// proven idempotent OR Continuity Guard reconciled the crash as
// UNKNOWN_TARGET_UNCHANGED. UNKNOWN_TARGET_MODIFIED is unconditionally refused.
package retry

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"recalldock.local/recalldock/internal/continuity"
)

var (
	ErrPreDispatchTransient = errors.New("transient backend startup transport failure")
	ErrUnsafeTargetModified = errors.New("safe retry refused: continuity reconciliation detected UNKNOWN_TARGET_MODIFIED")
	ErrOutcomeUnverified    = errors.New("safe retry refused: non-idempotent operation has unverified external outcome; inspect state first")
	ErrTargetTripwireOpen   = errors.New("safe retry refused: consecutive failures on this specific target reached tripwire cap")
)

type Policy struct {
	MaxRetries              uint64
	InitialInterval         time.Duration
	MaxInterval             time.Duration
	MaxConsecTargetFailures int
}

func DefaultPolicy() Policy {
	return Policy{
		MaxRetries:              2,
		InitialInterval:         25 * time.Millisecond,
		MaxInterval:             250 * time.Millisecond,
		MaxConsecTargetFailures: 3,
	}
}

type OperationSpec struct {
	TargetKey       string
	Idempotent      bool
	ConfirmedUnrun  bool // True only when failure occurred strictly BEFORE dispatch
	PriorResolution continuity.UnknownResolution
}

// Guard tracks consecutive failures PER TARGET so a broken endpoint stops
// spinning without penalizing or aborting unrelated healthy steps in long tasks.
type Guard struct {
	policy        Policy
	mu            sync.Mutex
	targetStreaks map[string]int
}

func NewGuard(p Policy) *Guard {
	if p.InitialInterval <= 0 {
		p.InitialInterval = 25 * time.Millisecond
	}
	if p.MaxInterval <= 0 {
		p.MaxInterval = 250 * time.Millisecond
	}
	if p.MaxConsecTargetFailures <= 0 {
		p.MaxConsecTargetFailures = 3
	}
	return &Guard{
		policy:        p,
		targetStreaks: make(map[string]int),
	}
}

func (g *Guard) CanAttemptOrRetry(spec OperationSpec, isRetry bool) (string, error) {
	// 1. Hard safety check against Continuity Guard reconciliation
	if spec.PriorResolution == continuity.ResolutionTargetModified && !spec.Idempotent {
		return "BLOCKED_TARGET_ALREADY_MODIFIED", ErrUnsafeTargetModified
	}
	if isRetry && !spec.Idempotent && !spec.ConfirmedUnrun && spec.PriorResolution != continuity.ResolutionTargetUnchanged {
		return "BLOCKED_OUTCOME_UNKNOWN_NON_IDEMPOTENT", ErrOutcomeUnverified
	}

	// 2. Per-target tripwire (never global task failure ratio!)
	if spec.TargetKey != "" {
		g.mu.Lock()
		streak := g.targetStreaks[spec.TargetKey]
		g.mu.Unlock()
		if streak >= g.policy.MaxConsecTargetFailures {
			return "BLOCKED_TARGET_TRIPWIRE_OPEN", fmt.Errorf("%w (%s: %d failures)", ErrTargetTripwireOpen, spec.TargetKey, streak)
		}
	}
	return "ALLOWED", nil
}

// Execute runs fn with bounded exponential backoff via cenkalti/backoff/v4 ONLY
// when every retry transition satisfies CanAttemptOrRetry.
func (g *Guard) Execute(ctx context.Context, spec OperationSpec, fn func(attempt int) (confirmedUnrunOnErr bool, err error)) (int, error) {
	if _, err := g.CanAttemptOrRetry(spec, false); err != nil {
		return 0, err
	}

	eb := backoff.NewExponentialBackOff()
	eb.InitialInterval = g.policy.InitialInterval
	eb.MaxInterval = g.policy.MaxInterval
	eb.Multiplier = 2.0
	eb.RandomizationFactor = 0.1
	eb.Reset()

	bo := backoff.WithContext(backoff.WithMaxRetries(eb, g.policy.MaxRetries), ctx)
	attempts := 0

	err := backoff.Retry(func() error {
		if attempts > 0 {
			if _, gateErr := g.CanAttemptOrRetry(spec, true); gateErr != nil {
				return backoff.Permanent(gateErr)
			}
		}
		attempts++
		unrun, callErr := fn(attempts)
		if callErr == nil {
			if spec.TargetKey != "" {
				g.mu.Lock()
				delete(g.targetStreaks, spec.TargetKey)
				g.mu.Unlock()
			}
			return nil
		}
		spec.ConfirmedUnrun = unrun
		if spec.TargetKey != "" {
			g.mu.Lock()
			g.targetStreaks[spec.TargetKey]++
			streak := g.targetStreaks[spec.TargetKey]
			g.mu.Unlock()
			if streak >= g.policy.MaxConsecTargetFailures {
				return backoff.Permanent(fmt.Errorf("%w: %v", ErrTargetTripwireOpen, callErr))
			}
		}
		if _, gateErr := g.CanAttemptOrRetry(spec, true); gateErr != nil {
			return backoff.Permanent(gateErr)
		}
		return callErr
	}, bo)

	return attempts, err
}
