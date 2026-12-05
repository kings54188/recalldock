package workcapture

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"recalldock.local/recalldock/internal/opsstore"
)

const (
	DefaultPollInterval     = 25 * time.Second
	DefaultCooldown         = 45 * time.Second
	DefaultHeartbeat        = 4 * time.Minute
	DefaultHeartbeatSteps   = 4
	DefaultHeartbeatBytes   = 4096
	DefaultExitFlushTimeout = 120 * time.Millisecond
	MaxExitFlushTimeout     = 150 * time.Millisecond
)

// ObserverConfig configures the Phase 2 silent sidecar snapshot observer.
type ObserverConfig struct {
	CWD                            string
	Host                           string // "auto" | "antigravity" | "dsh" | "claude-code" | "codex"
	Lane                           string // optional explicit lane; empty uses per-session single slot
	AntigravityDir                 string // optional test override for ~/.gemini/antigravity-cli
	DSHSessionsDir                 string // optional test override for ~/.dsh/sessions
	ClaudeProjectsDir              string // optional test override for ~/.claude/projects
	CodexSessionsDir               string // optional test override for ~/.codex/sessions
	AllowActiveAntigravityFallback bool   // allows active-session workspace_uris fallback when launched in plugin dir
	PollInterval                   time.Duration
	Cooldown                       time.Duration
	HeartbeatInterval              time.Duration
	HeartbeatMinSteps              int
	HeartbeatMinBytes              int64
	AnomalyThreshold               float64
	ExitFlushTimeout               time.Duration
	MaxChars                       int
	Now                            func() time.Time
}

// ObserverStats reports observable sidecar metrics for tests and diagnostics.
type ObserverStats struct {
	PollTicks         int64
	StatNoChange      int64
	ParseRuns         int64
	SavesAttempted    int64
	SavesSucceeded    int64
	AnomalyTriggers   int64
	HeartbeatTriggers int64
	ExitFlushRuns     int64
	ExitFlushSaved    int64
	ErrorsIgnored     int64
	LastAnomalyScore  float64
	LastTrigger       string
	LastExitFlushMs   int64
	BoundSessionPath  string
}

// Observer runs a completely decoupled, silent, fail-open sidecar goroutine
// that watches the active host transcript by low-frequency stat polling,
// computes PatchCore-style continuous anomaly scores on incremental changes,
// persists zero-pollution single-slot safety-net snapshots, and performs a
// strictly bounded exit rescue flush on EOF / shutdown signals.
type Observer struct {
	store           *opsstore.Store
	cfg             ObserverConfig
	scorer          *AnomalyScorer
	unsupportedHost bool

	mu               sync.Mutex
	startedAt        time.Time
	boundHost        string
	boundSessionID   string
	boundPath        string
	boundTitle       string
	boundCWD         string
	boundIsLive      bool
	baselineSize     int64
	baselineModTime  time.Time
	lastStatSize     int64
	lastStatModTime  time.Time
	lastSavedSize    int64
	lastSavedModTime time.Time
	lastSavedAt      time.Time
	heartbeatAnchor  time.Time
	lastDeferredEval time.Time
	lastSavedSteps   int
	hasSavedOnce     bool
	ticksSinceLocate int
	stats            ObserverStats

	startOnce sync.Once
	stopOnce  sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}
	started   bool
}

// NewObserver constructs a sidecar observer with safe defaults and hard upper
// bounds on exit flush latency. Explicit unsupported hosts fail closed (zero
// polling, never falling back to HostAuto to avoid cross-host misattribution).
func NewObserver(store *opsstore.Store, cfg ObserverConfig) *Observer {
	rawHost := strings.ToLower(strings.TrimSpace(cfg.Host))
	unsupported := false
	switch {
	case rawHost == "":
		cfg.Host = HostAuto
	case rawHost == HostAuto || IsSupportedCaptureHost(rawHost):
		cfg.Host = rawHost
	default:
		cfg.Host = rawHost
		unsupported = true
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = DefaultCooldown
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = DefaultHeartbeat
	}
	if cfg.HeartbeatMinSteps <= 0 {
		cfg.HeartbeatMinSteps = DefaultHeartbeatSteps
	}
	if cfg.HeartbeatMinBytes <= 0 {
		cfg.HeartbeatMinBytes = DefaultHeartbeatBytes
	}
	if cfg.AnomalyThreshold <= 0 || cfg.AnomalyThreshold > 1 {
		cfg.AnomalyThreshold = DefaultAnomalyThreshold
	}
	if cfg.ExitFlushTimeout <= 0 {
		cfg.ExitFlushTimeout = DefaultExitFlushTimeout
	}
	if cfg.ExitFlushTimeout > MaxExitFlushTimeout {
		cfg.ExitFlushTimeout = MaxExitFlushTimeout
	}
	if cfg.MaxChars <= 0 {
		cfg.MaxChars = DefaultMaxChars
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Observer{
		store:           store,
		cfg:             cfg,
		scorer:          NewAnomalyScorer(),
		unsupportedHost: unsupported,
		startedAt:       cfg.Now(),
		stopCh:          make(chan struct{}),
		doneCh:          make(chan struct{}),
	}
}

// Start launches the silent background polling goroutine and returns immediately.
func (o *Observer) Start(ctx context.Context) {
	if o == nil || o.store == nil || o.unsupportedHost {
		return
	}
	o.startOnce.Do(func() {
		o.mu.Lock()
		o.started = true
		o.startedAt = o.cfg.Now()
		o.mu.Unlock()
		go o.runLoop(ctx)
	})
}

// Stats returns a thread-safe snapshot of observer counters.
func (o *Observer) Stats() ObserverStats {
	if o == nil {
		return ObserverStats{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stats
}

// BoundSession returns the currently bound host session metadata (if any).
func (o *Observer) BoundSession() (host, sessionID, cwd string, live bool) {
	if o == nil {
		return "", "", "", false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return strings.TrimSpace(o.boundHost), strings.TrimSpace(o.boundSessionID), strings.TrimSpace(o.boundCWD), o.boundIsLive
}

// CurrentSlotKey returns the deterministic snapshot slot key for the currently
// bound live host session ("session:<host>:<session_id>"), or "" when unbound
// or still holding a pre-startup historical session that has not proven live.
func (o *Observer) CurrentSlotKey() string {
	if o == nil {
		return ""
	}
	o.mu.Lock()
	live := o.boundIsLive
	host := strings.TrimSpace(o.boundHost)
	sessionID := strings.TrimSpace(o.boundSessionID)
	o.mu.Unlock()
	if !live || sessionID == "" {
		return ""
	}
	if host == "" {
		host = "unknown"
	}
	key := "session:" + host + ":" + sessionID
	if len(key) > 160 {
		key = key[:160]
	}
	return key
}

// StopAndFlush stops background polling and performs a strictly bounded
// (<= 150ms) final safety-net flush if the session has unsaved incremental
// progress. It NEVER hangs and NEVER panics.
func (o *Observer) StopAndFlush() ObserverStats {
	if o == nil || o.unsupportedHost {
		return ObserverStats{}
	}
	o.stopOnce.Do(func() {
		close(o.stopCh)
		o.mu.Lock()
		wasStarted := o.started
		o.mu.Unlock()
		if wasStarted {
			select {
			case <-o.doneCh:
			case <-time.After(25 * time.Millisecond):
			}
		}
		o.flushOnExitBounded()
	})
	return o.Stats()
}

func (o *Observer) runLoop(ctx context.Context) {
	defer close(o.doneCh)
	defer func() {
		if r := recover(); r != nil {
			o.recordIgnoredError()
		}
	}()

	// Initial lightweight stat-only bind (zero parsing, zero DB write).
	o.bindInitial(ctx)

	ticker := time.NewTicker(o.cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-o.stopCh:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			o.pollOnceSafe(ctx)
		}
	}
}

func (o *Observer) bindLocked(loc *LocatedSession, targetCWD string, info os.FileInfo, bindNow time.Time) (live bool, lastSize int64, lastMod time.Time) {
	o.boundHost = loc.Host
	o.boundSessionID = loc.SessionID
	o.boundPath = loc.Path
	o.boundTitle = loc.Title
	o.boundCWD = targetCWD
	o.heartbeatAnchor = bindNow
	o.lastDeferredEval = time.Time{}
	o.lastSavedSize = 0
	o.lastSavedModTime = time.Time{}
	o.lastSavedAt = time.Time{}
	o.lastSavedSteps = 0
	o.hasSavedOnce = false
	o.stats.BoundSessionPath = loc.Path

	// Condition (a): only mark live at bind time when the session file's ModTime
	// is strictly after observer startup (zero backward tolerance, preventing
	// rapid restarts from misbinding a just-finished historical session).
	live = !o.startedAt.IsZero() && info.ModTime().After(o.startedAt)
	o.boundIsLive = live
	if live {
		o.baselineSize = 0
		o.baselineModTime = time.Time{}
		o.lastStatSize = 0
		o.lastStatModTime = time.Time{}
		return true, 0, time.Time{}
	}
	o.baselineSize = info.Size()
	o.baselineModTime = info.ModTime()
	o.lastStatSize = info.Size()
	o.lastStatModTime = info.ModTime()
	return false, info.Size(), info.ModTime()
}

func (o *Observer) bindInitial(ctx context.Context) {
	cwd := o.resolvedCWD()
	loc, targetCWD := o.locateForObserver(ctx, cwd)
	if loc == nil || targetCWD == "" || IsPluginInstallDir(targetCWD) {
		return
	}
	info, err := os.Stat(loc.Path)
	if err != nil {
		return
	}
	now := o.cfg.Now()
	o.mu.Lock()
	o.bindLocked(loc, targetCWD, info, now)
	o.mu.Unlock()
}

func (o *Observer) pollOnceSafe(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			o.recordIgnoredError()
		}
	}()
	o.PollOnce(ctx)
}

// PollOnce executes one read-only stat check and, if the bound session grew,
// evaluates dual-track anomaly + heartbeat triggers. Exported for deterministic
// unit testing without sleep flakiness.
func (o *Observer) PollOnce(ctx context.Context) {
	if o == nil || o.store == nil || o.unsupportedHost || ctx.Err() != nil {
		return
	}
	cwd := o.resolvedCWD()
	if cwd == "" && !o.canUseAntigravityFallback() {
		return
	}

	o.mu.Lock()
	o.stats.PollTicks++
	boundPath := o.boundPath
	boundHost := o.boundHost
	boundSessionID := o.boundSessionID
	boundTitle := o.boundTitle
	boundCWD := o.boundCWD
	boundIsLive := o.boundIsLive
	startedAt := o.startedAt
	lastSize := o.lastStatSize
	lastMod := o.lastStatModTime
	o.ticksSinceLocate++
	shouldRelocate := boundPath == "" || !boundIsLive || o.ticksSinceLocate >= 3
	if shouldRelocate {
		o.ticksSinceLocate = 0
	}
	o.mu.Unlock()

	// Re-check session discovery on every tick while !boundIsLive, and
	// periodically once live to follow session switches.
	if shouldRelocate {
		if loc, targetCWD := o.locateForObserver(ctx, cwd); loc != nil && targetCWD != "" && !IsPluginInstallDir(targetCWD) && loc.Path != boundPath {
			if st, err := os.Stat(loc.Path); err == nil {
				bindNow := o.cfg.Now()
				o.mu.Lock()
				boundIsLive, lastSize, lastMod = o.bindLocked(loc, targetCWD, st, bindNow)
				boundHost, boundSessionID, boundPath, boundTitle, boundCWD = loc.Host, loc.SessionID, loc.Path, loc.Title, targetCWD
				startedAt = o.startedAt
				o.mu.Unlock()
			}
		}
	}

	if boundPath == "" {
		return
	}
	targetCWD := boundCWD
	if targetCWD == "" {
		targetCWD = cwd
	}
	if targetCWD == "" || IsPluginInstallDir(targetCWD) {
		return
	}

	info, err := os.Stat(boundPath)
	if err != nil {
		o.recordIgnoredError()
		// Bound file disappeared; clear so next tick re-discovers.
		o.mu.Lock()
		o.boundPath = ""
		o.boundHost = ""
		o.boundSessionID = ""
		o.boundCWD = ""
		o.boundIsLive = false
		o.heartbeatAnchor = time.Time{}
		o.lastDeferredEval = time.Time{}
		o.mu.Unlock()
		return
	}

	curSize := info.Size()
	curMod := info.ModTime()
	now := o.cfg.Now()

	// Fast zero-CPU idle path: file Size and ModTime unchanged -> zero parsing,
	// except when an earlier unsaved delta was deferred solely because
	// HeartbeatInterval had not yet elapsed and the interval has now been crossed.
	deferredHeartbeatDue := false
	if curSize == lastSize && curMod.Equal(lastMod) {
		o.mu.Lock()
		hasUnsaved := (!o.hasSavedOnce && (curSize != o.baselineSize || !curMod.Equal(o.baselineModTime))) ||
			(o.hasSavedOnce && (curSize != o.lastSavedSize || !curMod.Equal(o.lastSavedModTime)))
		heartbeatDue := hasUnsaved &&
			!o.heartbeatAnchor.IsZero() &&
			now.Sub(o.heartbeatAnchor) >= o.cfg.HeartbeatInterval &&
			(!o.hasSavedOnce || now.Sub(o.lastSavedAt) >= o.cfg.Cooldown) &&
			(o.lastDeferredEval.IsZero() || now.Sub(o.lastDeferredEval) >= o.cfg.HeartbeatInterval)
		if !heartbeatDue {
			o.stats.StatNoChange++
			o.mu.Unlock()
			return
		}
		deferredHeartbeatDue = true
		o.mu.Unlock()
	}

	// File changed (or a deferred heartbeat interval just matured): mark live
	// when condition (a) ModTime > startedAt or (b) observed file growth holds,
	// then parse read-only and compute PatchCore-style anomaly score.
	o.mu.Lock()
	if !o.boundIsLive {
		if (!startedAt.IsZero() && curMod.After(startedAt)) ||
			curSize > lastSize || curMod.After(lastMod) ||
			curSize > o.baselineSize || curMod.After(o.baselineModTime) {
			o.boundIsLive = true
		}
	}
	o.lastStatSize = curSize
	o.lastStatModTime = curMod
	o.stats.ParseRuns++
	o.mu.Unlock()

	parsed, err := parseByHost(boundHost, boundPath, boundSessionID, boundTitle)
	if err != nil || parsed == nil {
		o.recordIgnoredError()
		return
	}

	features := ExtractTrajectoryFeatures(parsed)
	o.mu.Lock()
	assess := o.scorer.Score(features)
	o.stats.LastAnomalyScore = assess.Score
	lastSavedAt := o.lastSavedAt
	heartbeatAnchor := o.heartbeatAnchor
	lastSavedSize := o.lastSavedSize
	lastSavedMod := o.lastSavedModTime
	lastSavedSteps := o.lastSavedSteps
	hasSaved := o.hasSavedOnce
	baselineSize := o.baselineSize
	if heartbeatAnchor.IsZero() {
		heartbeatAnchor = now
		o.heartbeatAnchor = now
	}
	o.mu.Unlock()

	// Enforce minimum cooldown between writes (prevents thrashing operations.db).
	if hasSaved && now.Sub(lastSavedAt) < o.cfg.Cooldown {
		return
	}

	hasUnsavedDelta := !hasSaved || curSize != lastSavedSize || !curMod.Equal(lastSavedMod)
	if !hasUnsavedDelta {
		return
	}

	deltaSteps := parsed.Telemetry.TotalSteps - lastSavedSteps
	refSize := lastSavedSize
	if !hasSaved {
		refSize = baselineSize
	}
	deltaBytes := curSize - refSize
	if deltaBytes < 0 {
		deltaBytes = curSize
	}

	trigger := ""
	switch {
	case assess.Score >= o.cfg.AnomalyThreshold:
		trigger = "anomaly"
	case (deltaSteps >= o.cfg.HeartbeatMinSteps || deltaBytes >= o.cfg.HeartbeatMinBytes) &&
		now.Sub(heartbeatAnchor) >= o.cfg.HeartbeatInterval:
		trigger = "heartbeat"
	}
	if trigger == "" {
		if deferredHeartbeatDue {
			o.mu.Lock()
			o.lastDeferredEval = now
			o.mu.Unlock()
		}
		return
	}

	saveCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	o.captureAndPersist(saveCtx, targetCWD, boundHost, boundSessionID, boundPath, curSize, curMod, parsed.Telemetry.TotalSteps, assess.Score, trigger)
}

func (o *Observer) flushOnExitBounded() {
	if o == nil || o.store == nil || o.unsupportedHost {
		return
	}
	started := time.Now()
	timeout := o.cfg.ExitFlushTimeout
	if timeout <= 0 || timeout > MaxExitFlushTimeout {
		timeout = DefaultExitFlushTimeout
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				o.recordIgnoredError()
			}
		}()

		flushCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		cwd := o.resolvedCWD()
		if cwd == "" && !o.canUseAntigravityFallback() {
			return
		}

		o.mu.Lock()
		boundHost := o.boundHost
		boundSessionID := o.boundSessionID
		boundPath := o.boundPath
		boundCWD := o.boundCWD
		boundIsLive := o.boundIsLive
		startedAt := o.startedAt
		baselineSize := o.baselineSize
		baselineMod := o.baselineModTime
		lastSavedSize := o.lastSavedSize
		lastSavedMod := o.lastSavedModTime
		hasSaved := o.hasSavedOnce
		o.stats.ExitFlushRuns++
		o.mu.Unlock()

		// If unbound or still holding a pre-startup historical session (!boundIsLive),
		// run one fast rediscovery within the exit budget so short sessions never
		// miss exit_rescue.
		discoveredNewPath := false
		if boundPath == "" || !boundIsLive {
			if loc, targetCWD := o.locateForObserver(flushCtx, cwd); loc != nil && targetCWD != "" && !IsPluginInstallDir(targetCWD) {
				if loc.Path != boundPath {
					boundHost = loc.Host
					boundSessionID = loc.SessionID
					boundPath = loc.Path
					boundCWD = targetCWD
					discoveredNewPath = true
				}
			}
		}
		if boundPath == "" {
			return
		}
		targetCWD := boundCWD
		if targetCWD == "" {
			targetCWD = cwd
		}
		if targetCWD == "" || IsPluginInstallDir(targetCWD) {
			return
		}

		info, err := os.Stat(boundPath)
		if err != nil || info.Size() == 0 {
			return
		}
		curSize := info.Size()
		curMod := info.ModTime()

		if discoveredNewPath {
			// Never rescue a newly discovered historical file that was not modified
			// after this observer started.
			if !startedAt.IsZero() && !curMod.After(startedAt) {
				return
			}
			o.mu.Lock()
			o.boundHost = boundHost
			o.boundSessionID = boundSessionID
			o.boundPath = boundPath
			o.boundCWD = targetCWD
			o.boundIsLive = true
			o.stats.BoundSessionPath = boundPath
			o.mu.Unlock()
		} else {
			// Skip exit flush if there is zero delta since last snapshot (or since startup if never saved).
			if hasSaved {
				if curSize == lastSavedSize && curMod.Equal(lastSavedMod) {
					return
				}
			} else {
				if curSize == baselineSize && curMod.Equal(baselineMod) {
					return
				}
			}
			if !boundIsLive {
				if (startedAt.IsZero() || !curMod.After(startedAt)) && !(curSize > baselineSize || curMod.After(baselineMod)) {
					return
				}
				o.mu.Lock()
				o.boundIsLive = true
				o.mu.Unlock()
			}
		}

		if o.captureAndPersist(flushCtx, targetCWD, boundHost, boundSessionID, boundPath, curSize, curMod, 0, 0, "exit_rescue") {
			o.mu.Lock()
			o.stats.ExitFlushSaved++
			o.mu.Unlock()
		}
	}()

	// Hard ceiling: never allow exit flush to block gateway shutdown beyond timeout + 10ms.
	select {
	case <-done:
	case <-time.After(timeout + 10*time.Millisecond):
		o.recordIgnoredError()
	}

	o.mu.Lock()
	o.stats.LastExitFlushMs = time.Since(started).Milliseconds()
	o.mu.Unlock()
}

func (o *Observer) captureAndPersist(ctx context.Context, cwd, host, sessionID, sessionPath string, curSize int64, curMod time.Time, steps int, anomalyScore float64, trigger string) bool {
	if strings.TrimSpace(cwd) == "" || IsPluginInstallDir(cwd) {
		o.recordIgnoredError()
		return false
	}
	o.mu.Lock()
	o.stats.SavesAttempted++
	o.mu.Unlock()

	opts := o.baseCaptureOptions(cwd)
	opts.Host = host
	opts.SessionID = sessionID
	opts.SessionPath = sessionPath
	opts.NoCreateRootMarker = true
	opts.TriggerReason = trigger
	opts.AnomalyScore = anomalyScore

	card, _, err := CaptureAndSave(ctx, o.store, opts)
	if err != nil {
		o.recordIgnoredError()
		return false
	}

	savedAt := o.cfg.Now()
	o.mu.Lock()
	if o.boundPath == "" || o.boundPath == sessionPath || (o.boundHost == host && o.boundSessionID == sessionID) {
		o.boundHost = host
		o.boundSessionID = sessionID
		o.boundPath = sessionPath
		if o.boundCWD == "" {
			o.boundCWD = cwd
		}
		// Condition (c): this observer instance actually persisted a snapshot for this slot.
		o.boundIsLive = true
		o.stats.BoundSessionPath = sessionPath
	}
	o.lastSavedSize = curSize
	o.lastSavedModTime = curMod
	o.lastSavedAt = savedAt
	o.heartbeatAnchor = savedAt
	o.lastDeferredEval = time.Time{}
	if steps > 0 {
		o.lastSavedSteps = steps
	}
	o.hasSavedOnce = true
	o.stats.SavesSucceeded++
	o.stats.LastTrigger = trigger
	if card.AnomalyScore > 0 {
		o.stats.LastAnomalyScore = card.AnomalyScore
	}
	switch trigger {
	case "anomaly":
		o.stats.AnomalyTriggers++
	case "heartbeat":
		o.stats.HeartbeatTriggers++
	}
	o.mu.Unlock()
	return true
}

func (o *Observer) baseCaptureOptions(cwd string) CaptureOptions {
	return CaptureOptions{
		CWD:                cwd,
		Host:               o.cfg.Host,
		Lane:               o.cfg.Lane,
		MaxChars:           o.cfg.MaxChars,
		AntigravityDir:     o.cfg.AntigravityDir,
		DSHSessionsDir:     o.cfg.DSHSessionsDir,
		ClaudeProjectsDir:  o.cfg.ClaudeProjectsDir,
		CodexSessionsDir:   o.cfg.CodexSessionsDir,
		NoCreateRootMarker: true,
		Now:                o.cfg.Now,
	}
}

func (o *Observer) canUseAntigravityFallback() bool {
	return o.cfg.AllowActiveAntigravityFallback && o.cfg.Host == HostAntigravity
}

func (o *Observer) locateForObserver(ctx context.Context, cwd string) (*LocatedSession, string) {
	if o.unsupportedHost {
		return nil, ""
	}
	if cwd != "" && !IsPluginInstallDir(cwd) {
		loc, _ := locateSession(ctx, o.baseCaptureOptions(cwd), cwd)
		if loc == nil {
			return nil, ""
		}
		targetCWD := cwd
		if loc.Host == HostDSH && loc.WorkspaceCWD != "" && !IsPluginInstallDir(loc.WorkspaceCWD) {
			targetCWD = loc.WorkspaceCWD
		}
		return loc, targetCWD
	}
	if !o.canUseAntigravityFallback() {
		return nil, ""
	}
	o.mu.Lock()
	startedAt := o.startedAt
	o.mu.Unlock()
	if startedAt.IsZero() {
		startedAt = o.cfg.Now()
	}
	loc, _ := locateActiveAntigravitySessionSince(ctx, o.cfg.AntigravityDir, startedAt.Add(-30*time.Second))
	if loc == nil || loc.WorkspaceCWD == "" || IsPluginInstallDir(loc.WorkspaceCWD) {
		return nil, ""
	}
	return loc, loc.WorkspaceCWD
}

func (o *Observer) resolvedCWD() string {
	if strings.TrimSpace(o.cfg.CWD) != "" {
		return canonicalPath(o.cfg.CWD)
	}
	if o.canUseAntigravityFallback() {
		return ""
	}
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return canonicalPath(wd)
}

func (o *Observer) recordIgnoredError() {
	o.mu.Lock()
	o.stats.ErrorsIgnored++
	o.mu.Unlock()
}

func parseByHost(host, path, sessionID, title string) (*ParsedSession, error) {
	switch host {
	case HostAntigravity:
		return parseAntigravityTranscript(path, sessionID, title)
	case HostDSH:
		return parseDSHSession(path, sessionID)
	case HostClaudeCode:
		return parseClaudeSession(path, sessionID)
	case HostCodex:
		return parseCodexSession(path, sessionID)
	default:
		lower := strings.ToLower(strings.ReplaceAll(path, "\\", "/"))
		if strings.HasSuffix(lower, ".zstd") {
			return parseDSHSession(path, sessionID)
		}
		if strings.Contains(lower, "/.claude/projects/") {
			return parseClaudeSession(path, sessionID)
		}
		if strings.Contains(lower, "/.codex/sessions/") || strings.Contains(lower, "/rollout-") {
			return parseCodexSession(path, sessionID)
		}
		return parseAntigravityTranscript(path, sessionID, title)
	}
}
