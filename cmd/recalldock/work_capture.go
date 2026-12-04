package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"recalldock.local/recalldock/internal/opsstore"
	"recalldock.local/recalldock/internal/workcapture"
)

func runWorkCapture(args []string) error {
	allowedValue := map[string]bool{
		"--host":      true,
		"--cwd":       true,
		"--lane":      true,
		"--max-chars": true,
	}
	allowedFlag := map[string]bool{
		"--dry-run": true,
		"--json":    true,
	}
	values := map[string]string{}
	flags := map[string]bool{}
	for i := 0; i < len(args); i++ {
		key := args[i]
		if _, ok := values[key]; ok || flags[key] {
			return fmt.Errorf("duplicate work capture option %s", key)
		}
		if allowedFlag[key] {
			flags[key] = true
			continue
		}
		if !allowedValue[key] || i+1 >= len(args) {
			return fmt.Errorf("unknown work capture option or missing value: %s", key)
		}
		i++
		values[key] = args[i]
	}

	host := values["--host"]
	if host == "" {
		host = workcapture.HostAuto
	}
	switch strings.ToLower(strings.TrimSpace(host)) {
	case workcapture.HostAuto, workcapture.HostAntigravity, workcapture.HostDSH, workcapture.HostClaudeCode, workcapture.HostCodex:
	default:
		return fmt.Errorf("invalid --host %q (want auto|antigravity|dsh|claude-code|codex)", host)
	}

	maxChars := workcapture.DefaultMaxChars
	if rawMax, ok := values["--max-chars"]; ok {
		n, err := strconv.Atoi(rawMax)
		if err != nil || n < workcapture.MinMaxChars || n > workcapture.MaxAllowedChars {
			return fmt.Errorf("--max-chars must be an integer between %d and %d", workcapture.MinMaxChars, workcapture.MaxAllowedChars)
		}
		maxChars = n
	}

	cwd := values["--cwd"]
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	lane := strings.TrimSpace(values["--lane"])
	if lane != "" {
		if err := opsstore.ValidateSelection(cwd, lane); err != nil {
			return err
		}
	}

	opts := workcapture.CaptureOptions{
		CWD:                cwd,
		Host:               host,
		Lane:               lane,
		MaxChars:           maxChars,
		NoCreateRootMarker: true,
		TriggerReason:      "manual",
	}

	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if flags["--dry-run"] {
		card, err := workcapture.Capture(ctx, opts)
		if err != nil {
			return err
		}
		return printWorkCaptureOutput(card, nil, true, flags["--json"], time.Since(started))
	}

	dir, err := opsstore.DataDir()
	if err != nil {
		return err
	}
	s, err := opsstore.Open(dir, true)
	if err != nil {
		return err
	}
	defer s.Close()

	card, saved, err := workcapture.CaptureAndSave(ctx, s, opts)
	if err != nil {
		return err
	}
	return printWorkCaptureOutput(card, &saved, false, flags["--json"], time.Since(started))
}

func printWorkCaptureOutput(card workcapture.SnapshotCard, saved *opsstore.DeterministicSnapshot, dryRun, asJSON bool, elapsed time.Duration) error {
	if asJSON {
		payload := map[string]any{
			"dry_run":    dryRun,
			"elapsed_ms": elapsed.Milliseconds(),
			"snapshot":   card,
		}
		if saved != nil {
			payload["slot_key"] = saved.SlotKey
			payload["updated_at"] = saved.UpdatedAt
		}
		enc, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(enc))
		return nil
	}

	if card.Rendered == "" {
		return errors.New("empty deterministic snapshot rendered")
	}

	keys := make([]string, 0, len(card.SectionStatus))
	for k := range card.SectionStatus {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	statusParts := make([]string, 0, len(keys))
	for _, k := range keys {
		statusParts = append(statusParts, fmt.Sprintf("%s=%s", k, card.SectionStatus[k]))
	}

	modeLabel := "saved"
	if dryRun {
		modeLabel = "dry-run (no DB write)"
	}
	fmt.Printf("work capture [%s]\n", modeLabel)
	fmt.Printf("  kind: %s\n", card.Kind)
	fmt.Printf("  host: %s | session: %s\n", card.Host, nonEmpty(card.SessionID, "none"))
	fmt.Printf("  cwd: %s", card.CWD)
	if card.Lane != "" {
		fmt.Printf(" | lane: %s", card.Lane)
	}
	if saved != nil {
		fmt.Printf(" | slot: %s", saved.SlotKey)
	}
	fmt.Println()
	fmt.Printf("  chars: %d/%d | bytes: %d | truncated: %v | redacted: %d | skipped_sensitive: %d | elapsed: %dms\n",
		card.CharCount, card.MaxChars, card.ByteCount, card.Truncated, card.RedactedCount, card.SkippedSensitive, elapsed.Milliseconds())
	fmt.Printf("  sections: %s\n", strings.Join(statusParts, ", "))
	fmt.Println("---")
	fmt.Println(card.Rendered)
	return nil
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}
