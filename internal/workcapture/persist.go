package workcapture

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"recalldock.local/recalldock/internal/opsstore"
)

// ToOpsRecord converts a captured SnapshotCard into an operations.db single-slot
// deterministic_snapshot safety-net record.
func (c SnapshotCard) ToOpsRecord() opsstore.DeterministicSnapshot {
	return opsstore.DeterministicSnapshot{
		Kind:          KindDeterministicSnapshot,
		Root:          c.CWD,
		Lane:          c.Lane,
		Host:          c.Host,
		HostSessionID: c.SessionID,
		SessionPath:   c.SessionPath,
		Goal:          c.Goal,
		Summary:       c.Summary,
		Card:          c.Rendered,
		CharCount:     c.CharCount,
		Truncated:     c.Truncated,
		RedactedCount: c.RedactedCount,
		AnomalyScore:  c.AnomalyScore,
		TriggerReason: c.TriggerReason,
		SectionStatus: c.SectionStatus,
		CapturedAt:    c.CapturedAt,
	}
}

// CaptureAndSave runs Capture and writes the resulting deterministic_snapshot
// into store using single-slot in-place overwrite (never overwriting formal
// work_checkpoint records). Honors opts.NoCreateRootMarker for zero-pollution
// background auto-snapshots.
func CaptureAndSave(ctx context.Context, store *opsstore.Store, opts CaptureOptions) (SnapshotCard, opsstore.DeterministicSnapshot, error) {
	if store == nil {
		return SnapshotCard{}, opsstore.DeterministicSnapshot{}, errors.New("operations store is required")
	}
	isAuto := strings.TrimSpace(opts.TriggerReason) != "" && strings.ToLower(strings.TrimSpace(opts.TriggerReason)) != "manual"
	if isAuto && (strings.TrimSpace(opts.CWD) == "" || IsPluginInstallDir(opts.CWD)) {
		return SnapshotCard{}, opsstore.DeterministicSnapshot{}, fmt.Errorf("refusing to persist auto-snapshot to plugin directory %q", opts.CWD)
	}
	card, err := Capture(ctx, opts)
	if err != nil {
		return SnapshotCard{}, opsstore.DeterministicSnapshot{}, err
	}
	if isAuto && (strings.TrimSpace(card.CWD) == "" || IsPluginInstallDir(card.CWD)) {
		return card, opsstore.DeterministicSnapshot{}, fmt.Errorf("refusing to persist auto-snapshot to plugin directory %q", card.CWD)
	}
	saved, err := store.SaveDeterministicSnapshotWithOptions(ctx, card.CWD, card.ToOpsRecord(), opsstore.DeterministicSaveOptions{
		NoCreateRootMarker: opts.NoCreateRootMarker,
	})
	if err != nil {
		return card, opsstore.DeterministicSnapshot{}, err
	}
	return card, saved, nil
}
