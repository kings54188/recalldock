// Package rabm implements RecallDock's experimental Adaptive Behavior Model
// (Stage 2 online prototype). It is strictly opt-in (default OFF) and enforces:
//   - Frozen Stage 1 Pareto model parameters (verified by SHA-256).
//   - Per-session flock-serialized, crash-safe, 0700/0600 state persistence.
//   - R0-A demand-driven context/memory activation (never blocks normal tasks).
//   - R3/R4 graduated intervention where ML scores can only trigger L1/L2
//     guidance, while L3 temporary side-effect gating requires deterministic
//     repeated non-progressing side-effect invariants and always allows
//     read-only diagnostics, RecallDock tools, and user termination.
package rabm

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

//go:embed assets/rabm_slim_v1.json
var embeddedSlimBundle []byte

// ExpectedFrozenSlimSHA256 locks the Stage 1 model artifact so Stage 2 online
// experiments cannot silently drift or retune on test fixtures.
const ExpectedFrozenSlimSHA256 = "10ebf72e481c7b19e47c2d49a14496e8e5285d2e5f04cea990f3938d60ec5e38"

const FeatureDim = 12

type Mode string

const (
	ModeOff      Mode = "off"
	ModeObserve  Mode = "observe"
	ModeNudge    Mode = "nudge"
	ModeAdaptive Mode = "adaptive"
)

// ResolveMode reads RECALLDOCK_EXPERIMENTAL_RABM. Unset or unrecognized values
// default safely to ModeOff so production behavior is 100% untouched.
func ResolveMode() Mode {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("RECALLDOCK_EXPERIMENTAL_RABM")))
	switch raw {
	case "observe", "shadow":
		return ModeObserve
	case "nudge", "remind":
		return ModeNudge
	case "adaptive", "gate", "on", "1", "true":
		return ModeAdaptive
	default:
		return ModeOff
	}
}

type ModelBundle struct {
	Format         string    `json:"format"`
	FeatureDim     int       `json:"feature_dim"`
	Scaler         ScalerCfg `json:"scaler"`
	B1Weights      []float64 `json:"b1_weights"`
	B1SortedCalMax []float64 `json:"b1_sorted_cal_max"`
	B4bKNN         KNNCfg    `json:"b4b_knn"`
	B4cDeltaMaha   MahaCfg   `json:"b4c_delta_maha"`
	B5Hybrid       HybridCfg `json:"b5_hybrid"`
}

type ScalerCfg struct {
	Median []float64 `json:"median"`
	Scale  []float64 `json:"scale"`
}

type KNNCfg struct {
	K            int         `json:"k"`
	Prototypes   [][]float64 `json:"prototypes"`
	SortedCalMax []float64   `json:"sorted_cal_max"`
	Theta005     float64     `json:"theta_005"`
}

type MahaCfg struct {
	Loc          []float64   `json:"loc"`
	Precision    [][]float64 `json:"precision"`
	SortedCalMax []float64   `json:"sorted_cal_max"`
	Theta005     float64     `json:"theta_005"`
}

type HybridCfg struct {
	Components   []string  `json:"components"`
	Weights      []float64 `json:"weights"`
	SortedCalMax []float64 `json:"sorted_cal_max"`
	Theta005     float64   `json:"theta_005"`
}

func LoadFrozenModel() (*ModelBundle, error) {
	b, _, err := LoadModelWithOverride("")
	return b, err
}

// LoadModelWithOverride loads the embedded frozen Stage 1 bundle (23.9 KB) by
// default, or an explicit regular-file external override (`overridePath` or
// `RECALLDOCK_RABM_MODEL_PATH`, symlinks rejected) when configured.
func LoadModelWithOverride(overridePath string) (bundle *ModelBundle, source string, err error) {
	ext := strings.TrimSpace(overridePath)
	if ext == "" {
		ext = strings.TrimSpace(os.Getenv("RECALLDOCK_RABM_MODEL_PATH"))
	}
	if ext != "" {
		if !filepath.IsAbs(ext) {
			return nil, "external_override", errors.New("external RABM model path must be absolute")
		}
		info, lerr := os.Lstat(ext)
		if lerr != nil {
			return nil, "external_override", fmt.Errorf("stat external RABM model: %w", lerr)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, "external_override", ErrSymlinkRejected
		}
		if info.Size() == 0 || info.Size() > 5*1024*1024 {
			return nil, "external_override", errors.New("external RABM model exceeds 5 MiB bound")
		}
		raw, rerr := os.ReadFile(ext)
		if rerr != nil {
			return nil, "external_override", rerr
		}
		b, perr := ParseAndValidateBundle(raw)
		return b, "external_override", perr
	}
	sum := sha256.Sum256(embeddedSlimBundle)
	got := hex.EncodeToString(sum[:])
	if got != ExpectedFrozenSlimSHA256 {
		return nil, "embedded_frozen_v1", fmt.Errorf("frozen Stage 1 model digest mismatch: got %s want %s", got, ExpectedFrozenSlimSHA256)
	}
	b, perr := ParseAndValidateBundle(embeddedSlimBundle)
	return b, "embedded_frozen_v1", perr
}

func ParseAndValidateBundle(raw []byte) (*ModelBundle, error) {
	if len(raw) == 0 || len(raw) > 5*1024*1024 {
		return nil, errors.New("invalid model bundle size")
	}
	var m ModelBundle
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m.Format != "recalldock-rabm-slim-v1" && m.Format != "recalldock-rabm-v1" {
		return nil, fmt.Errorf("unsupported model format %q", m.Format)
	}
	if m.FeatureDim != FeatureDim || len(m.Scaler.Median) != FeatureDim || len(m.Scaler.Scale) != FeatureDim || len(m.B1Weights) != FeatureDim {
		return nil, errors.New("feature dimension mismatch")
	}
	for i := 0; i < FeatureDim; i++ {
		if !isFinite(m.Scaler.Median[i]) || !isFinite(m.Scaler.Scale[i]) || m.Scaler.Scale[i] <= 0 {
			return nil, fmt.Errorf("invalid scaler parameter at dim %d", i)
		}
	}
	if len(m.B4cDeltaMaha.Loc) != 2*FeatureDim || len(m.B4cDeltaMaha.Precision) != 2*FeatureDim {
		return nil, errors.New("invalid B4c precision dimensions")
	}
	if len(m.B5Hybrid.Weights) != 3 || !isFinite(m.B5Hybrid.Theta005) {
		return nil, errors.New("invalid B5 hybrid configuration")
	}
	return &m, nil
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func (m *ModelBundle) Transform(x [FeatureDim]float64) [FeatureDim]float64 {
	var z [FeatureDim]float64
	for i := 0; i < FeatureDim; i++ {
		v := (x[i] - m.Scaler.Median[i]) / m.Scaler.Scale[i]
		if v < -10.0 {
			v = -10.0
		} else if v > 25.0 {
			v = 25.0
		}
		z[i] = v
	}
	return z
}

func ConformalScore(sortedMax []float64, s float64) float64 {
	n := len(sortedMax)
	if n == 0 || !isFinite(s) {
		return 0.0
	}
	idx := sort.SearchFloat64s(sortedMax, s)
	nGe := n - idx
	p := (1.0 + float64(nGe)) / float64(n+1)
	return 1.0 - p
}

func conformalPlusSurplus(sortedCal []float64, s float64) float64 {
	c := ConformalScore(sortedCal, s)
	if len(sortedCal) == 0 {
		return c
	}
	top := sortedCal[len(sortedCal)-1]
	if top < 1e-6 {
		top = 1e-6
	}
	surplus := 0.0
	if s > top {
		surplus = (s - top) / top
	}
	return c + 0.25*surplus
}

type StepScores struct {
	B1StatCycle float64 `json:"b1"`
	B4bKNN      float64 `json:"b4b"`
	B4cDeltaM   float64 `json:"b4c"`
	B5Hybrid    float64 `json:"b5"`
}

func (m *ModelBundle) ScoreStep(state *SessionState, x [FeatureDim]float64) StepScores {
	t := state.StepIdx - 1
	z := m.Transform(x)

	var b1 float64
	if t >= 4 {
		top1, top2, top3 := 0.0, 0.0, 0.0
		for i := 0; i < FeatureDim; i++ {
			pos := z[i]
			if pos < 0 {
				pos = 0
			}
			v := pos * m.B1Weights[i]
			if v >= top1 {
				top3, top2, top1 = top2, top1, v
			} else if v >= top2 {
				top3, top2 = top2, v
			} else if v > top3 {
				top3 = v
			}
		}
		b1 = (top1 + top2 + top3) / 3.0
	}

	var dz [FeatureDim]float64
	if len(state.B4cPrevZ) == FeatureDim {
		for i := 0; i < FeatureDim; i++ {
			dz[i] = z[i] - state.B4cPrevZ[i]
			state.B4cPrevZ[i] = z[i]
		}
	} else {
		state.B4cPrevZ = make([]float64, FeatureDim)
		copy(state.B4cPrevZ, z[:])
	}

	var b4c float64
	if t >= 4 {
		var f [2 * FeatureDim]float64
		for i := 0; i < FeatureDim; i++ {
			f[i] = z[i] - m.B4cDeltaMaha.Loc[i]
			f[FeatureDim+i] = dz[i] - m.B4cDeltaMaha.Loc[FeatureDim+i]
		}
		quad := 0.0
		for i := 0; i < 2*FeatureDim; i++ {
			row := m.B4cDeltaMaha.Precision[i]
			rowSum := 0.0
			for j := 0; j < 2*FeatureDim; j++ {
				rowSum += row[j] * f[j]
			}
			quad += f[i] * rowSum
		}
		if quad > 0 {
			b4c = math.Sqrt(quad)
		}
	}

	var b4b float64
	if t >= 4 && len(m.B4bKNN.Prototypes) > 0 {
		d1, d2, d3 := math.MaxFloat64, math.MaxFloat64, math.MaxFloat64
		for _, proto := range m.B4bKNN.Prototypes {
			sq := 0.0
			for j := 0; j < FeatureDim; j++ {
				diff := proto[j] - z[j]
				sq += diff * diff
			}
			dist := math.Sqrt(sq)
			if dist <= d1 {
				d3, d2, d1 = d2, d1, dist
			} else if dist <= d2 {
				d3, d2 = d2, dist
			} else if dist < d3 {
				d3 = dist
			}
		}
		kMean := (d1 + d2 + d3) / 3.0
		state.B4bEWMA = 0.45*kMean + 0.55*state.B4bEWMA
		b4b = state.B4bEWMA
	}

	var b5 float64
	if t >= 4 {
		wSum := m.B5Hybrid.Weights[0] + m.B5Hybrid.Weights[1] + m.B5Hybrid.Weights[2]
		b5 = (m.B5Hybrid.Weights[0]*conformalPlusSurplus(m.B4cDeltaMaha.SortedCalMax, b4c) +
			m.B5Hybrid.Weights[1]*conformalPlusSurplus(m.B4bKNN.SortedCalMax, b4b) +
			m.B5Hybrid.Weights[2]*conformalPlusSurplus(m.B1SortedCalMax, b1)) / wSum
	}

	return StepScores{B1StatCycle: b1, B4bKNN: b4b, B4cDeltaM: b4c, B5Hybrid: b5}
}
