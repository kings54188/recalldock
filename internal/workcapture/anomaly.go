package workcapture

import (
	"math"
	"strings"
)

const (
	// DefaultAnomalyThreshold is the mild PatchCore-style normalized distance
	// score [0,1] above which the sidecar observer silently captures a safety-net
	// snapshot (never blocking or injecting messages).
	DefaultAnomalyThreshold = 0.55

	anomalyFeatureDim    = 5
	anomalyDistanceScale = 0.55
)

// TrajectoryFeatures holds the 5-dimensional normalized [0,1] trajectory
// feature vector extracted from a parsed session window.
type TrajectoryFeatures struct {
	ConsecutiveFailureRate float64 `json:"consecutive_failure_rate"`
	FileChurnRatio         float64 `json:"file_churn_ratio"`
	StepStallDensity       float64 `json:"step_stall_density"`
	ErrorBurstRate         float64 `json:"error_burst_rate"`
	RetryChurnRate         float64 `json:"retry_churn_rate"`
}

func (f TrajectoryFeatures) Vector() [anomalyFeatureDim]float64 {
	return [anomalyFeatureDim]float64{
		clamp01(f.ConsecutiveFailureRate),
		clamp01(f.FileChurnRatio),
		clamp01(f.StepStallDensity),
		clamp01(f.ErrorBurstRate),
		clamp01(f.RetryChurnRate),
	}
}

// AnomalyAssessment records the PatchCore-style nearest-prototype distance and
// bounded continuous anomaly score [0,1].
type AnomalyAssessment struct {
	Score       float64            `json:"score"`
	MinDistance float64            `json:"min_distance"`
	Features    TrajectoryFeatures `json:"features"`
}

// AnomalyScorer implements a lightweight PatchCore-style nearest-prototype
// anomaly scorer over normalized trajectory features (zero external deps,
// aligned with RecallDock RABM's normal-prototype distance paradigm).
type AnomalyScorer struct {
	prototypes [][anomalyFeatureDim]float64
	weights    [anomalyFeatureDim]float64
	localBank  [][anomalyFeatureDim]float64
	maxLocal   int
}

// NewAnomalyScorer builds a scorer seeded with healthy coding-session coreset
// prototypes representing normal exploration, edit-build-pass, single-fix, and
// multi-file refactor trajectories.
func NewAnomalyScorer() *AnomalyScorer {
	return &AnomalyScorer{
		prototypes: [][anomalyFeatureDim]float64{
			{0.00, 0.05, 0.10, 0.00, 0.00}, // steady read/exploration
			{0.05, 0.25, 0.15, 0.05, 0.00}, // normal edit-build-pass cycle
			{0.25, 0.30, 0.20, 0.25, 0.05}, // normal single compile/test error followed by fix
			{0.05, 0.15, 0.25, 0.05, 0.00}, // broad multi-file refactor
		},
		weights:  [anomalyFeatureDim]float64{1.45, 1.00, 0.90, 1.35, 1.25},
		maxLocal: 4,
	}
}

// ExtractTrajectoryFeatures computes the 5-D trajectory feature vector from a
// ParsedSession's lightweight telemetry and recent window.
func ExtractTrajectoryFeatures(ps *ParsedSession) TrajectoryFeatures {
	if ps == nil {
		return TrajectoryFeatures{}
	}
	t := ps.Telemetry

	// 1. Consecutive failure rate + overall command error ratio.
	cmdErrRate := 0.0
	if t.TotalCommands > 0 {
		cmdErrRate = float64(t.TotalCommandErrors) / float64(t.TotalCommands)
	}
	consecNorm := clamp01(float64(t.ConsecutiveFailures) / 3.0)
	consecFailureRate := clamp01(0.75*consecNorm + 0.25*cmdErrRate)

	// 2. Repeated same-file rewrite churn.
	maxFileEdits := 0
	for _, cnt := range t.RecentEditCounts {
		if cnt > maxFileEdits {
			maxFileEdits = cnt
		}
	}
	fileChurn := 0.0
	if maxFileEdits >= 2 {
		// 2 edits -> ~0.25, 3 -> ~0.55, 4 -> ~0.80, >=5 -> 1.0
		fileChurn = clamp01(float64(maxFileEdits-1) / 3.5)
	}

	// 3. Step stall density: high command/error activity with low checklist completion or
	// repeated errors without successful resolution.
	stall := 0.0
	if t.TotalSteps >= 4 {
		activeOrFailedChecklist := 0
		for _, item := range ps.Checklist {
			st := strings.ToLower(strings.TrimSpace(item.Status))
			if st == "failed" || st == "in_progress" {
				activeOrFailedChecklist++
			}
		}
		errToStep := float64(t.RecentErrorEvents) / float64(max(t.TotalSteps, 1))
		turns := max(t.TotalUserTurns, 1)
		stepsPerTurn := float64(t.TotalSteps) / float64(turns)
		densityTerm := clamp01((stepsPerTurn - 8.0) / 24.0)
		stall = clamp01(0.50*clamp01(errToStep*3.0) + 0.30*densityTerm + 0.20*clamp01(float64(activeOrFailedChecklist)/3.0))
	}

	// 4. Error burst rate in the recent window.
	recentErrs := max(len(ps.RecentErrors), t.ConsecutiveFailures)
	errorBurst := clamp01(float64(recentErrs) / 4.0)

	// 5. Retry churn rate: repeated failing command signatures.
	maxRepeatFail := 0
	for _, cnt := range t.FailingCmdCounts {
		if cnt > maxRepeatFail {
			maxRepeatFail = cnt
		}
	}
	retryChurn := 0.0
	if maxRepeatFail >= 2 {
		retryChurn = clamp01(float64(maxRepeatFail-1) / 2.5)
	}

	return TrajectoryFeatures{
		ConsecutiveFailureRate: consecFailureRate,
		FileChurnRatio:         fileChurn,
		StepStallDensity:       stall,
		ErrorBurstRate:         errorBurst,
		RetryChurnRate:         retryChurn,
	}
}

// Score computes the weighted Euclidean nearest-prototype distance against the
// normal coreset + session-local healthy bank, and maps it continuously to [0,1].
func (s *AnomalyScorer) Score(f TrajectoryFeatures) AnomalyAssessment {
	v := f.Vector()
	minDist := math.MaxFloat64

	checkBank := func(bank [][anomalyFeatureDim]float64) {
		for _, proto := range bank {
			d := weightedEuclidean(v, proto, s.weights)
			if d < minDist {
				minDist = d
			}
		}
	}
	checkBank(s.prototypes)
	checkBank(s.localBank)
	if minDist == math.MaxFloat64 {
		minDist = 0
	}

	// Smooth monotonic mapping d -> [0, 1): d == anomalyDistanceScale -> 0.50.
	score := minDist / (minDist + anomalyDistanceScale)
	score = math.Round(clamp01(score)*1000) / 1000

	// PatchCore-style online adaptation: absorb clearly healthy observations into
	// the bounded session-local normal memory bank.
	if score < 0.25 && f.ConsecutiveFailureRate < 0.15 && f.ErrorBurstRate < 0.20 {
		s.addLocalPrototype(v)
	}

	return AnomalyAssessment{
		Score:       score,
		MinDistance: math.Round(minDist*1000) / 1000,
		Features:    f,
	}
}

func (s *AnomalyScorer) addLocalPrototype(v [anomalyFeatureDim]float64) {
	if s.maxLocal <= 0 {
		return
	}
	for _, existing := range s.localBank {
		if weightedEuclidean(v, existing, s.weights) < 0.08 {
			return
		}
	}
	if len(s.localBank) >= s.maxLocal {
		s.localBank = append(s.localBank[:0], s.localBank[1:]...)
	}
	s.localBank = append(s.localBank, v)
}

func weightedEuclidean(a, b, w [anomalyFeatureDim]float64) float64 {
	sum := 0.0
	for i := 0; i < anomalyFeatureDim; i++ {
		diff := a[i] - b[i]
		sum += w[i] * diff * diff
	}
	return math.Sqrt(sum)
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func recordTelemetryEdit(t *SessionTelemetry, path string) {
	if t.RecentEditCounts == nil {
		t.RecentEditCounts = make(map[string]int, 8)
	}
	key := strings.TrimSpace(path)
	if key == "" {
		return
	}
	if len(t.RecentEditCounts) >= 32 && t.RecentEditCounts[key] == 0 {
		return
	}
	t.RecentEditCounts[key]++
}

func recordTelemetryFailingCmd(t *SessionTelemetry, cmd string) {
	if t.FailingCmdCounts == nil {
		t.FailingCmdCounts = make(map[string]int, 8)
	}
	sig := singleLineClip(strings.TrimSpace(cmd), 64)
	if sig == "" {
		return
	}
	if len(t.FailingCmdCounts) >= 32 && t.FailingCmdCounts[sig] == 0 {
		return
	}
	t.FailingCmdCounts[sig]++
}
