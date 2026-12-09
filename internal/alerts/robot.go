package alerts

import (
	"context"
	"strings"
	"sync"
	"time"
)

// AlertsOutput provides machine-readable alert information
type AlertsOutput struct {
	GeneratedAt time.Time    `json:"generated_at"`
	Active      []Alert      `json:"active"`
	Resolved    []Alert      `json:"resolved,omitempty"`
	Summary     AlertSummary `json:"summary"`
	Config      Config       `json:"config"`
}

func generatorOwnsAlertSource(source string) bool {
	source = strings.TrimSpace(source)
	return source == "agents" || strings.HasPrefix(source, "agents:") ||
		source == stuckAlertSourceRoot || strings.HasPrefix(source, stuckAlertSourceRoot+":") ||
		source == "disk" || source == "beads"
}

func preserveUnmanagedAlertSources(active []Alert, failed []string) []string {
	preserved := make(map[string]struct{}, len(failed))
	merged := make([]string, 0, len(failed)+len(active))
	for _, source := range failed {
		if _, exists := preserved[source]; exists {
			continue
		}
		preserved[source] = struct{}{}
		merged = append(merged, source)
	}
	for _, alert := range active {
		if generatorOwnsAlertSource(alert.Source) {
			continue
		}
		if _, exists := preserved[alert.Source]; exists {
			continue
		}
		preserved[alert.Source] = struct{}{}
		merged = append(merged, alert.Source)
	}
	return merged
}

// Generation is one alert generation: the process tracker's active and
// resolved alerts once it absorbed the run, and which sources the run checked.
type Generation struct {
	Active   []Alert
	Resolved []Alert
	Coverage *Coverage
}

// Coverage reports which alert sources one generation checked. A source the
// generation checked would have re-detected any of its alerts that still
// held under the generation's settings, so such an alert's absence from that
// generation is a confirmed clear under those settings, in any process:
// unlike the tracker's resolved list, it does not depend on the process
// having seen the alert active. Only for HostWide types is it a clear under
// every project's settings.
type Coverage struct {
	enabled       bool
	sessionFilter string
	failed        map[string]bool
}

// NewCoverage records the coverage of a generation run with cfg whose
// failed sources (checks that errored or were not run) are failed.
func NewCoverage(cfg Config, failed []string) *Coverage {
	coverage := &Coverage{
		enabled:       cfg.Enabled,
		sessionFilter: strings.TrimSpace(cfg.SessionFilter),
		failed:        make(map[string]bool, len(failed)),
	}
	for _, source := range failed {
		coverage.failed[strings.TrimSpace(source)] = true
	}
	return coverage
}

// Checked reports whether the generation checked the source that alerts of
// alertType for session are filed under. It is false for types the generator
// does not re-check on every run, for sessions outside the run's session
// filter, and for a source whose check failed or did not run.
func (c *Coverage) Checked(alertType AlertType, session string) bool {
	if c == nil || !c.enabled {
		return false
	}
	source, scope, ok := periodicAlertSource(alertType, session)
	if !ok {
		return false
	}
	if scope != scopeProject && c.sessionFilter != "" && strings.TrimSpace(session) != c.sessionFilter {
		return false
	}
	return !alertSourceFailed(source, c.failed)
}

// HostWide reports whether a generation for any project reaches the same
// verdict on alerts of alertType: they are read from the whole tmux server
// and judged by rules no project setting changes (agent_crashed, agent_error,
// rate_limit). agent_stuck and context_warning are read from the whole server
// too, but judged against a project's agent_stuck_minutes and
// context_warning_threshold, so a generation with another project's settings
// can miss one that still holds; disk and tracker alerts are read from the
// generation's own project. Neither kind is HostWide.
func HostWide(alertType AlertType) bool {
	_, scope, ok := periodicAlertSource(alertType, "")
	return ok && scope == scopeHost
}

// Rechecks reports whether every generation re-checks alerts of alertType.
// The others (rotation, compaction, robot-published alerts) are raised and
// cleared by their publishers, in the process that published them.
func Rechecks(alertType AlertType) bool {
	_, _, ok := periodicAlertSource(alertType, "")
	return ok
}

// SharedGenerationMaxAge is how long the last generation run stands in for
// the alert reads (GenerateAndTrack, GetActiveAlerts) that follow it in the
// same process with a configuration it serves. It matches serve's refresh
// interval, and is far longer than the gap between a CLI command's refresh
// and its own read.
const SharedGenerationMaxAge = 15 * time.Second

// ReadGenerationTimeout bounds how long an alert read waits for, or runs, a
// generation, as the projection refresh's deadline bounds its own.
const ReadGenerationTimeout = 10 * time.Second

// completeGenerationRetention is how long a complete generation is kept for
// a read that could get no fresh one.
const completeGenerationRetention = time.Hour

// generationKey is every Config field that changes a generation's verdicts.
type generationKey struct {
	enabled                 bool
	agentStuckMinutes       int
	diskLowThresholdGB      float64
	mailBacklogThreshold    int
	beadStaleHours          int
	resolvedPruneMinutes    int
	projectsDir             string
	sessionFilter           string
	contextWarningThreshold float64
	// judgesStuck: agent_stuck is on and output-change evidence was supplied.
	judgesStuck bool
	// readsContext: context warnings are on and a usage source was supplied.
	readsContext bool
}

func generationKeyFor(cfg Config) generationKey {
	return generationKey{
		enabled:                 cfg.Enabled,
		agentStuckMinutes:       cfg.AgentStuckMinutes,
		diskLowThresholdGB:      cfg.DiskLowThresholdGB,
		mailBacklogThreshold:    cfg.MailBacklogThreshold,
		beadStaleHours:          cfg.BeadStaleHours,
		resolvedPruneMinutes:    cfg.ResolvedPruneMinutes,
		projectsDir:             strings.TrimSpace(cfg.ProjectsDir),
		sessionFilter:           strings.TrimSpace(cfg.SessionFilter),
		contextWarningThreshold: cfg.ContextWarningThreshold,
		judgesStuck:             NewGenerator(cfg).judgesStuck(),
		readsContext:            cfg.PaneContextUsage != nil && cfg.ContextWarningThreshold > 0,
	}
}

// serves reports whether a generation run with key g answers a request for
// key r: the same settings and project, and at least r's evidence. A
// generation that judged agent_stuck from output records serves a request
// that could not (its own run would keep the agent_stuck verdicts the
// tracker last reached, which are that generation's); never the reverse.
func (g generationKey) serves(r generationKey) bool {
	settings, requested := g, r
	settings.judgesStuck, requested.judgesStuck = false, false
	settings.readsContext, requested.readsContext = false, false
	return settings == requested && (g.judgesStuck || !r.judgesStuck) && (g.readsContext || !r.readsContext)
}

// generations runs this process's alert generations one at a time and keeps
// the complete ones. Every generation captures every pane and runs br and bv;
// overlapping ones only multiply that load, and their tracker updates would
// interleave. A caller that finds one running waits for it and takes its
// result when it serves the caller's configuration, so callers never queue
// behind a line of each other's generations.
var generations = struct {
	mu      sync.Mutex
	running *runningGeneration
	// latest is the last generation run, when it completed: nil after one
	// that was cut short.
	latest *completeGeneration
	// complete holds each configuration's newest complete generation, for a
	// read that could get no fresh one.
	complete map[generationKey]completeGeneration
}{complete: make(map[generationKey]completeGeneration)}

type runningGeneration struct {
	key  generationKey
	done chan struct{}
	// result is the generation, set before done closes, when it completed.
	result *Generation
}

type completeGeneration struct {
	key        generationKey
	generation *Generation
	finished   time.Time
}

// sharedGenerationLocked returns the last generation run when it completed
// within SharedGenerationMaxAge and serves key, or nil. Only the last one:
// the verdicts a generation could not reach itself (agent_stuck without
// output records, a source whose check failed) are the tracker's earlier
// ones carried over, and a later generation, of any configuration, may have
// judged them since. The caller holds generations.mu.
func sharedGenerationLocked(key generationKey) *Generation {
	latest := generations.latest
	if latest == nil || !latest.key.serves(key) || time.Since(latest.finished) >= SharedGenerationMaxAge {
		return nil
	}
	return latest.generation
}

// newestGenerationLocked returns the newest complete generation of any age
// that serves key, or nil. The caller holds generations.mu.
func newestGenerationLocked(key generationKey) *Generation {
	var newest completeGeneration
	for candidate, complete := range generations.complete {
		if candidate.serves(key) && (newest.generation == nil || complete.finished.After(newest.finished)) {
			newest = complete
		}
	}
	return newest.generation
}

// generate runs one alert generation for cfg bounded by ctx, or takes one:
// a running generation that serves cfg (waiting for it, bounded by ctx), or,
// with reuse, the last generation run (sharedGenerationLocked). It returns
// ctx's error, with no generation, when ctx ends before it could run or take
// one, and alongside its own generation when ctx cut that short. Only a
// complete generation is kept for others.
func generate(ctx context.Context, cfg Config, reuse bool) (*Generation, error) {
	key := generationKeyFor(cfg)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		generations.mu.Lock()
		if reuse {
			if shared := sharedGenerationLocked(key); shared != nil {
				generations.mu.Unlock()
				return shared, nil
			}
		}
		if running := generations.running; running != nil {
			generations.mu.Unlock()
			select {
			case <-running.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if running.result != nil && running.key.serves(key) {
				return running.result, nil
			}
			continue
		}
		running := &runningGeneration{key: key, done: make(chan struct{})}
		generations.running = running
		generations.mu.Unlock()
		return runSharedGeneration(ctx, cfg, running)
	}
}

// runSharedGeneration runs the generation running stands for, keeps it when
// it completes, and releases the callers waiting on it.
func runSharedGeneration(ctx context.Context, cfg Config, running *runningGeneration) (generation *Generation, err error) {
	defer func() {
		finished := time.Now()
		generations.mu.Lock()
		generations.running = nil
		generations.latest = nil
		if generation != nil && err == nil {
			running.result = generation
			complete := completeGeneration{key: running.key, generation: generation, finished: finished}
			generations.latest = &complete
			generations.complete[running.key] = complete
			for key, kept := range generations.complete {
				if finished.Sub(kept.finished) > completeGenerationRetention {
					delete(generations.complete, key)
				}
			}
		}
		generations.mu.Unlock()
		close(running.done)
	}()
	generation = runGeneration(ctx, cfg)
	return generation, ctx.Err()
}

// runGeneration generates alerts and folds them into the process tracker.
// The caller holds the running slot (generations.running).
func runGeneration(ctx context.Context, cfg Config) *Generation {
	tracker := GetGlobalTracker()
	SetGlobalTrackerConfig(cfg)

	generator := NewGenerator(cfg)
	detected, failed := generator.GenerateAll(ctx)
	if cfg.Enabled {
		failed = preserveUnmanagedAlertSources(tracker.GetActive(), failed)
	}
	tracker.Update(detected, failed)

	active, resolved := tracker.GetAll()
	return &Generation{Active: active, Resolved: resolved, Coverage: NewCoverage(cfg, failed)}
}

// Generate runs one alert generation bounded by ctx and folds it into the
// process tracker. While another generation is running in this process it
// waits for it, bounded by ctx, and takes its result when that generation
// serves cfg; it never takes an earlier complete generation, which a previous
// refresh may already have counted. It returns ctx's error, with no
// generation, if ctx ends before it could run or take one. When ctx ends
// during its run, the checks it cut short are reported unchecked in the
// returned Coverage and ctx's error is returned alongside the generation.
// Every complete generation is kept for the reads that follow it.
func Generate(ctx context.Context, cfg Config) (*Generation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return generate(ctx, cfg, false)
}

// View is what an alert read reports: the generator's verdicts (agent, disk
// and tracker alerts) from one generation run with a configuration that
// serves the read's, and the alerts other publishers (rotation, compaction,
// disk trajectory, robot-published) hold in the process tracker now.
type View struct {
	Active   []Alert
	Resolved []Alert
}

// Summary aggregates the view's alerts.
func (v View) Summary() AlertSummary {
	return summarizeAlerts(v.Active, len(v.Resolved))
}

// GenerateAndTrack brings the process tracker up to date for cfg and reports
// it as a View. It takes the last generation run when that completed within
// SharedGenerationMaxAge and serves cfg, or the one running, and otherwise
// runs one, waiting and running for at most ReadGenerationTimeout in all.
// When it could neither take nor finish one in that time it reports its own
// cut-short run, or else the newest complete generation that serves cfg, or
// else the tracker as it stands.
func GenerateAndTrack(cfg Config) View {
	ctx, cancel := context.WithTimeout(context.Background(), ReadGenerationTimeout)
	defer cancel()
	generation, _ := generate(ctx, cfg, true)
	if generation == nil {
		generations.mu.Lock()
		generation = newestGenerationLocked(generationKeyFor(cfg))
		generations.mu.Unlock()
	}
	return viewOf(generation, GetGlobalTracker())
}

// viewOf combines generation's generator verdicts with the alerts other
// publishers hold in tracker now. A nil generation reports the tracker.
func viewOf(generation *Generation, tracker *Tracker) View {
	liveActive, liveResolved := tracker.GetAll()
	if generation == nil {
		return View{Active: liveActive, Resolved: liveResolved}
	}
	pick := func(judged, live []Alert) []Alert {
		picked := make([]Alert, 0, len(judged)+len(live))
		for _, alert := range judged {
			if generatorOwnsAlertSource(alert.Source) {
				picked = append(picked, cloneAlertValue(alert))
			}
		}
		for _, alert := range live {
			if !generatorOwnsAlertSource(alert.Source) {
				picked = append(picked, alert)
			}
		}
		sortAlerts(picked)
		return picked
	}
	return View{Active: pick(generation.Active, liveActive), Resolved: pick(generation.Resolved, liveResolved)}
}

// GetActiveAlerts returns the active alerts GenerateAndTrack reports.
func GetActiveAlerts(cfg Config) []Alert {
	return GenerateAndTrack(cfg).Active
}

// ToConfigAlerts converts config.AlertsConfig to alerts.Config
func ToConfigAlerts(enabled bool, agentStuckMinutes int, diskLowThresholdGB float64, mailBacklogThreshold, beadStaleHours int, contextWarningThreshold float64, resolvedPruneMinutes int, projectsDir string) Config {
	return Config{
		Enabled:                 enabled,
		AgentStuckMinutes:       agentStuckMinutes,
		DiskLowThresholdGB:      diskLowThresholdGB,
		MailBacklogThreshold:    mailBacklogThreshold,
		BeadStaleHours:          beadStaleHours,
		ContextWarningThreshold: contextWarningThreshold,
		ResolvedPruneMinutes:    resolvedPruneMinutes,
		ProjectsDir:             projectsDir,
	}
}
