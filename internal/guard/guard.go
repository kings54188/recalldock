// Package guard coordinates the Gateway runtime guards and operator diagnostics.
package guard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"recalldock.local/recalldock/internal/rabm"
	"recalldock.local/recalldock/internal/verifier"
)

type PrivacyMode string

const (
	PrivacyOff    PrivacyMode = "off"
	PrivacyWarn   PrivacyMode = "warn"
	PrivacyStrict PrivacyMode = "strict"
)

type ContinuityMode string

const (
	ContinuityOff    ContinuityMode = "off"
	ContinuityActive ContinuityMode = "on"
	ContinuityStrict ContinuityMode = "strict" // Require durable pre-side-effect fsync or block before execution
)

const perModuleTimeout = 2500 * time.Millisecond

type RuntimeSwitches struct {
	RABM         rabm.Mode      `json:"rabm"`
	Continuity   ContinuityMode `json:"continuity"`
	Privacy      PrivacyMode    `json:"privacy"`
	Verifier     bool           `json:"verifier"`
	Retry        bool           `json:"retry"`
	AutoSnapshot bool           `json:"auto_snapshot"`
}

// ResolveSwitches resolves effective switches using default DataDir and no host/cwd filter.
// Prefer ResolveEffective(dataDir, host, cwd) when host or workspace context is known.
func ResolveSwitches() RuntimeSwitches {
	return ResolveEffective("", "", "").Switches
}

func (s RuntimeSwitches) AnyEnabled() bool {
	return s.Continuity != ContinuityOff || s.Privacy != PrivacyOff || s.Verifier || s.Retry
}

// LoadOperatorContract loads an optional operator-authorized verification contract
// from `<DataDir>/contracts/<streamKey>.json` (outside model-writable workspace!).
func LoadOperatorContract(dataDir, root, lane string) *verifier.Contract {
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(root) == "" || strings.TrimSpace(lane) == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(CanonicalPath(root) + "\x00" + strings.TrimSpace(lane)))
	key := hex.EncodeToString(sum[:16])
	cPath := filepath.Join(CanonicalPath(dataDir), "contracts", key+".json")
	raw, ok := readSmallRegularFile(cPath, 64*1024)
	if !ok {
		return nil
	}
	var c verifier.Contract
	if json.Unmarshal(raw, &c) != nil {
		return nil
	}
	return &c
}

func extractTargetPaths(root string, args map[string]any) []string {
	var paths []string
	for _, key := range []string{"path", "file_path", "Path", "file", "TargetFile", "target_file", "source_path", "target_path"} {
		value, _ := args[key].(string)
		if value == "" || (!filepath.IsAbs(value) && !filepath.IsAbs(root)) {
			continue
		}
		if !filepath.IsAbs(value) {
			value = filepath.Join(root, value)
		}
		paths = append(paths, value)
	}
	return paths
}
