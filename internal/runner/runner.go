// Package runner drives the polling loop: it pulls a query from the generator,
// executes it through the active search adapter, records metrics, and waits the
// configured interval before the next one. It owns and enforces the tool's pace
// so that the compiled-in safety floor cannot be circumvented.
package runner

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/mhue-ai/timpi-cise/internal/alert"
	"github.com/mhue-ai/timpi-cise/internal/config"
	"github.com/mhue-ai/timpi-cise/internal/generate"
	"github.com/mhue-ai/timpi-cise/internal/metrics"
	"github.com/mhue-ai/timpi-cise/internal/reslog"
	"github.com/mhue-ai/timpi-cise/internal/search"
)

// maxBackoff caps how long the loop will wait after repeated failures.
const maxBackoff = 15 * time.Minute

// Runner coordinates generation + execution on a rate-limited loop.
type Runner struct {
	// ctl serializes the control transitions (Start, Stop, UpdateConfig, Close)
	// end-to-end, including waiting for the loop goroutine to drain. mu alone
	// cannot do that: it must stay droppable while a transition blocks on an
	// in-flight step, or the loop could never finish that step.
	ctl     sync.Mutex
	mu      sync.Mutex
	cfg     config.Config
	cfgPath string
	log     *slog.Logger
	gen     *generate.Generator
	adapter search.Adapter
	met     *metrics.Metrics
	alerter *alert.Alerter
	res     *reslog.Writer
	running bool
	stopCh  chan struct{}
	done    chan struct{} // closed by the loop goroutine when it has fully exited
	fails   int
	// lastNet is when the most recent network query was issued. It survives
	// Stop/Start so toggling the loop cannot squeeze more than one live query
	// into the safety floor's window. Dry-run steps do not touch it.
	lastNet time.Time
}

// New creates a Runner from an initial config. It does not start polling.
func New(cfg config.Config, cfgPath string, met *metrics.Metrics, log *slog.Logger) *Runner {
	cfg.Sanitize()
	if log == nil {
		log = slog.Default()
	}
	r := &Runner{
		cfg:     cfg,
		cfgPath: cfgPath,
		log:     log,
		gen:     generate.New(cfg.Generation, log),
		adapter: search.Build(cfg),
		met:     met,
		alerter: alert.New(cfg.Alerts, log),
	}
	r.applyResultsLog(cfg)
	return r
}

// ActiveAlerts returns the currently-firing alert messages.
func (r *Runner) ActiveAlerts() []string {
	r.mu.Lock()
	a := r.alerter
	r.mu.Unlock()
	return a.Active()
}

// Config returns a copy of the current config.
func (r *Runner) Config() config.Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg
}

// AdapterName returns the active adapter name.
func (r *Runner) AdapterName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.adapter.Name()
}

// Running reports whether the loop is active.
func (r *Runner) Running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

// CSVInfo reports the CSV-source term count and any load error, for the UI.
func (r *Runner) CSVInfo() (count int, errMsg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	count = r.gen.CSVCount()
	if err := r.gen.CSVError(); err != nil {
		errMsg = err.Error()
	}
	return
}

// ResultsCSVPath returns the current CSV results-log path ("" if disabled).
func (r *Runner) ResultsCSVPath() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.res == nil {
		return ""
	}
	return r.res.Path()
}

// UpdateConfig validates and applies a new config, rebuilding the generator,
// adapter, and results log. It persists the config to disk. The change takes
// effect on the next loop iteration if polling is active.
func (r *Runner) UpdateConfig(c config.Config) error {
	c.Sanitize()
	if err := c.Validate(); err != nil {
		return err
	}
	r.ctl.Lock()
	defer r.ctl.Unlock()

	// Quiesce a running loop before swapping, so the old adapter and results
	// writer are idle when they are closed — never yanked out from under an
	// in-flight step. The loop is restarted below; the safety floor's holdoff
	// keeps the restart from issuing an early query.
	wasRunning := r.haltLoop()

	r.mu.Lock()
	oldAdapter := r.adapter
	r.cfg = c
	r.gen = generate.New(c.Generation, r.log)
	r.adapter = search.Build(c)
	r.alerter.Reconfigure(c.Alerts) // preserve cooldown/active state across saves
	r.fails = 0
	path := r.cfgPath
	r.mu.Unlock()

	closeAdapter(oldAdapter) // releases the browser if the old adapter held one
	r.applyResultsLog(c)
	r.log.Info("config updated", "mode", c.Mode, "source", c.Generation.Source, "poll_seconds", c.PollSeconds)
	if wasRunning {
		r.spawnLoop()
	}
	if path != "" {
		return config.Save(path, c)
	}
	return nil
}

// applyResultsLog opens or closes the CSV results writer to match the config.
// The whole decide-close-open-assign sequence happens under one lock hold, so
// two concurrent callers cannot both open a writer and orphan one of them.
func (r *Runner) applyResultsLog(c config.Config) {
	r.mu.Lock()
	defer r.mu.Unlock()

	cur := r.res
	curPath := ""
	if cur != nil {
		curPath = cur.Path()
	}
	want := c.Logging.CSVResults
	wantPath := c.ResultsCSVPath()

	if !want {
		if cur != nil {
			if err := cur.Close(); err != nil {
				r.log.Warn("closing results CSV failed", "path", curPath, "err", err)
			}
			r.res = nil
		}
		return
	}
	if cur != nil && curPath == wantPath {
		return // already open at the right path
	}
	if cur != nil {
		if err := cur.Close(); err != nil {
			r.log.Warn("closing results CSV failed", "path", curPath, "err", err)
		}
	}
	w, err := reslog.Open(wantPath, r.log)
	if err != nil {
		r.log.Error("could not open results CSV", "path", wantPath, "err", err)
		r.res = nil
		return
	}
	r.res = w
	r.log.Info("results CSV log", "path", wantPath)
}

// Start begins polling. It is a no-op if already running or if the current
// config is invalid.
func (r *Runner) Start() error {
	r.ctl.Lock()
	defer r.ctl.Unlock()

	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return nil
	}
	if err := r.cfg.Validate(); err != nil {
		r.mu.Unlock()
		return err
	}
	r.fails = 0
	mode := r.cfg.Mode
	poll := r.cfg.PollSeconds
	r.mu.Unlock()

	r.met.SetRunning(true)
	r.log.Info("polling started", "mode", mode, "poll_seconds", poll)
	r.spawnLoop()
	return nil
}

// Stop halts polling and waits for any in-flight step to finish, so that when
// Stop returns the runner is genuinely idle — no goroutine still holds the
// adapter, and an immediate Start cannot overlap with the old loop. It is a
// no-op if not running.
func (r *Runner) Stop() {
	r.ctl.Lock()
	defer r.ctl.Unlock()
	if !r.haltLoop() {
		return
	}
	r.met.SetRunning(false)
	r.log.Info("polling stopped")
}

// spawnLoop marks the runner running and starts the loop goroutine. The caller
// must hold ctl and have ensured no previous loop is alive.
func (r *Runner) spawnLoop() {
	stop := make(chan struct{})
	done := make(chan struct{})
	r.mu.Lock()
	r.running = true
	r.stopCh = stop
	r.done = done
	r.mu.Unlock()
	go r.loop(stop, done)
}

// haltLoop signals the loop to stop and blocks until its goroutine has fully
// exited (the in-flight step's contexts are cancelled, so this is prompt). It
// reports whether a loop was running. The caller must hold ctl.
func (r *Runner) haltLoop() bool {
	r.mu.Lock()
	if !r.running {
		r.mu.Unlock()
		return false
	}
	r.running = false
	close(r.stopCh)
	r.stopCh = nil
	done := r.done
	r.done = nil
	r.mu.Unlock()
	if done != nil {
		<-done
	}
	return true
}

func (r *Runner) loop(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	for {
		select {
		case <-stop:
			return
		default:
		}

		// Honor the safety floor across Stop/Start: if a network query ran less
		// than the floor ago (in this loop or a previous one), wait out the
		// remainder first. Without this, toggling Stop/Start N times a minute
		// would issue N immediate queries.
		if hold := r.holdoff(); hold > 0 {
			r.log.Info("waiting out the rate-limit floor before the next query", "wait", hold.Round(time.Second))
			select {
			case <-stop:
				return
			case <-time.After(hold):
			}
		}

		wait := r.safeStep(stop)

		select {
		case <-stop:
			return
		case <-time.After(wait):
		}
	}
}

// holdoff returns how long the loop must wait before the next query to keep at
// least the safety floor between consecutive network queries. Dry-run mode
// sends nothing, so it is never held back (and never sets lastNet).
func (r *Runner) holdoff() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cfg.Mode == config.ModeDryRun || r.lastNet.IsZero() {
		return 0
	}
	floor := config.MinPollSeconds * time.Second
	if elapsed := time.Since(r.lastNet); elapsed < floor {
		return floor - elapsed
	}
	return 0
}

// safeStep runs one step with panic recovery so an unexpected failure in an
// adapter or generator is logged rather than silently killing the loop. On a
// panic it waits one base interval before retrying.
func (r *Runner) safeStep(stop <-chan struct{}) (wait time.Duration) {
	defer func() {
		if rec := recover(); rec != nil {
			r.log.Error("recovered from panic in query step", "panic", rec, "stack", string(debug.Stack()))
			// Treat a panic as a failure so backoff applies (avoids hammering on
			// a persistent panic); nextWait handles the fail counter and floor.
			wait = r.nextWait(r.Config(), false, 0)
		}
	}()
	return r.step(stop)
}

// step runs exactly one query and returns how long to wait before the next.
func (r *Runner) step(stop <-chan struct{}) time.Duration {
	r.mu.Lock()
	gen := r.gen
	adapter := r.adapter
	cfg := r.cfg
	res := r.res
	alerter := r.alerter
	r.mu.Unlock()

	// Everything in the step descends from stepCtx, which is cancelled when the
	// loop is told to stop — so Stop (and Close, and a config save) never waits
	// out a full model-generation or browser-render budget to drain.
	stepCtx, stepCancel := context.WithCancel(context.Background())
	defer stepCancel()
	go func() {
		select {
		case <-stop:
			stepCancel()
		case <-stepCtx.Done():
		}
	}()

	// Generation gets its own bounded context so a slow model server (e.g. a
	// heavy reasoning model) cannot eat the search's time budget — if generation
	// exceeds this, it falls back to the built-in CPU generator.
	genCtx, genCancel := context.WithTimeout(stepCtx, 30*time.Second)
	q := gen.Next(genCtx)
	genCancel()

	// The search gets a fresh, independent budget so it is never shortened by a
	// slow generation step. In browser mode the budget follows the configured
	// render timeout (plus slack for navigation and teardown) so raising
	// browser.timeout_seconds past 60 is not silently capped here.
	budget := 60 * time.Second
	if cfg.Mode == config.ModeBrowser {
		if b := time.Duration(cfg.Browser.TimeoutSeconds)*time.Second + 15*time.Second; b > budget {
			budget = b
		}
	}
	ctx, cancel := context.WithTimeout(stepCtx, budget)
	defer cancel()
	// Stamp the floor timestamp immediately before the query goes out, not at
	// step start: generation can eat its full 30s budget first, and a floor
	// measured from before it would let the next query follow this one by
	// floor-minus-30s — undercutting the guarantee the field's comment makes.
	if cfg.Mode != config.ModeDryRun {
		r.mu.Lock()
		r.lastNet = time.Now()
		r.mu.Unlock()
	}
	result, err := adapter.Search(ctx, q.Text)

	// A step cancelled by Stop, Close, or a config save is a user action, not
	// a failed query: recording it would pollute the failure stats, write a
	// phantom failed row to the CSV, and could fire a "things went wrong"
	// webhook for pressing a button. Drain quietly; the loop is exiting.
	if err != nil && stepCtx.Err() != nil {
		return r.nextWait(cfg, true, 0)
	}

	summary := metrics.ResultSummary{
		Time:      time.Now(),
		Query:     q.Text,
		Kind:      q.Kind,
		Mode:      cfg.Mode,
		Status:    result.Status,
		Count:     result.Count,
		LatencyMS: result.LatencyMS,
		OK:        err == nil,
	}
	if err != nil {
		summary.Err = err.Error()
	}
	summary.Note = result.Note
	for i, it := range result.Items {
		if i >= 3 {
			break
		}
		summary.Preview = append(summary.Preview, metrics.PreviewItem{
			Title:   it.Title,
			URL:     it.URL,
			Snippet: it.Snippet,
		})
		if it.Title != "" {
			summary.TopTitles = append(summary.TopTitles, it.Title)
		}
	}

	// Assertions: evaluate when globally enabled or when this query carries a
	// per-query "must contain" (golden) expectation.
	if cfg.Assertions.Enabled || q.MustContain != "" {
		pass, msg := evaluateAssertions(cfg.Assertions, q, result, err)
		summary.AssertPass = &pass
		summary.AssertMsg = msg
	}

	r.met.Record(summary)
	if res != nil {
		if werr := res.Write(summary); werr != nil {
			r.log.Error("results CSV write failed", "err", werr)
		}
	}
	if err != nil {
		r.log.Warn("query failed", "query", q.Text, "status", result.Status, "err", err)
	} else {
		r.log.Debug("query ok", "query", q.Text, "kind", q.Kind, "count", result.Count, "latency_ms", result.LatencyMS)
	}
	if summary.AssertPass != nil && !*summary.AssertPass {
		r.log.Warn("assertion failed", "query", q.Text, "detail", summary.AssertMsg)
	}
	alerter.Check(r.met)

	return r.nextWait(cfg, err == nil, result.RetryAfter)
}

// evaluateAssertions checks a result against the global assertions plus any
// per-query "must contain" expectation, returning pass/fail and a reason string.
func evaluateAssertions(a config.Assertions, q generate.Query, res search.Result, err error) (bool, string) {
	var fails []string
	if err != nil {
		fails = append(fails, "request failed: "+err.Error())
	}
	if a.MinResults > 0 && res.Count < a.MinResults {
		fails = append(fails, fmt.Sprintf("got %d results, want >= %d", res.Count, a.MinResults))
	}
	if a.MaxLatencyMS > 0 && res.LatencyMS > int64(a.MaxLatencyMS) {
		fails = append(fails, fmt.Sprintf("latency %dms > %dms", res.LatencyMS, a.MaxLatencyMS))
	}
	if q.MustContain != "" && !resultsContain(res.Items, q.MustContain) {
		fails = append(fails, fmt.Sprintf("no result contains %q", q.MustContain))
	}
	if len(fails) == 0 {
		return true, ""
	}
	return false, strings.Join(fails, "; ")
}

// resultsContain reports whether any result item contains needle (case-
// insensitive) in its title, URL, or snippet.
func resultsContain(items []search.Item, needle string) bool {
	n := strings.ToLower(needle)
	for _, it := range items {
		if strings.Contains(strings.ToLower(it.Title), n) ||
			strings.Contains(strings.ToLower(it.URL), n) ||
			strings.Contains(strings.ToLower(it.Snippet), n) {
			return true
		}
	}
	return false
}

// nextWait computes the delay before the next query, honoring the safety floor,
// jitter, server-requested Retry-After, and exponential backoff on failures.
func (r *Runner) nextWait(cfg config.Config, ok bool, retryAfter time.Duration) time.Duration {
	base := time.Duration(cfg.PollSeconds) * time.Second
	if base < config.MinPollSeconds*time.Second {
		base = config.MinPollSeconds * time.Second
	}

	r.mu.Lock()
	if ok {
		r.fails = 0
	} else {
		r.fails++
	}
	fails := r.fails
	r.mu.Unlock()

	wait := base
	if !ok {
		// Exponential backoff: base * 2^min(fails,4), capped.
		mult := 1 << min(fails, 4)
		wait = base * time.Duration(mult)
	}
	if retryAfter > wait {
		wait = retryAfter
	}
	if wait > maxBackoff {
		wait = maxBackoff
	}

	// Add jitter (only on the happy path; backoff already spreads load).
	if ok && cfg.JitterSeconds > 0 {
		wait += time.Duration(rand.IntN(cfg.JitterSeconds+1)) * time.Second
	}
	return wait
}

// Close stops polling (if running) and releases resources (results log, browser).
func (r *Runner) Close() {
	r.Stop() // waits for the loop goroutine to exit before we close its writer
	r.mu.Lock()
	res := r.res
	r.res = nil
	adapter := r.adapter
	r.mu.Unlock()
	closeAdapter(adapter)
	if res != nil {
		if err := res.Close(); err != nil {
			r.log.Warn("closing results CSV failed", "err", err)
		}
	}
}

// closeAdapter closes an adapter that holds resources (e.g. the browser).
func closeAdapter(a search.Adapter) {
	if c, ok := a.(interface{ Close() error }); ok && c != nil {
		_ = c.Close()
	}
}
