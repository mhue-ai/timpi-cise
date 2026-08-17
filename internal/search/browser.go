package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/mhue-ai/timpi-cise/internal/config"
)

// browserAdapter drives a real search UI in a headless Chrome/Edge/Chromium and
// scrapes the rendered results. It is the faithful way to exercise a search site
// that renders client-side (e.g. timpi.com's Blazor app, which has no REST API).
//
// A single browser is launched lazily and reused across queries. The runner is
// single-flight, so no locking of the browser context is needed for correctness,
// but a mutex guards lazy initialization and Close.
type browserAdapter struct {
	cfg config.Browser
	ua  string

	mu         sync.Mutex
	alloc      context.Context
	cancelA    context.CancelFunc
	brCtx      context.Context
	cancelB    context.CancelFunc
	started    bool
	closed     bool // Close was called; ensure() must never relaunch
	failStreak int  // consecutive Search failures; triggers a browser relaunch
}

// teardownLocked cancels the browser and marks it stopped so the next ensure()
// relaunches a fresh one. The caller must hold a.mu.
func (a *browserAdapter) teardownLocked() {
	if a.cancelB != nil {
		a.cancelB()
	}
	if a.cancelA != nil {
		a.cancelA()
	}
	a.started = false
	a.failStreak = 0
}

func newBrowserAdapter(cfg config.Browser, userAgent string) *browserAdapter {
	return &browserAdapter{cfg: cfg, ua: userAgent}
}

func (a *browserAdapter) Name() string { return "browser" }

// ensure lazily launches the browser on first use. It honors ctx during the
// launch wait: Stop, Close, and config saves cancel the step's context, and a
// launch that ignored that would block the caller's drain for up to 45s on a
// slow or broken Chrome install — the dashboard's Stop button hanging on a
// browser that is still starting.
func (a *browserAdapter) ensure(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		// A Search that was in flight when this adapter was retired (config
		// change, shutdown) must not relaunch a browser nothing will ever close.
		return fmt.Errorf("browser adapter is closed")
	}
	if a.started {
		return nil
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("headless", a.cfg.Headless),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-first-run", true),
		chromedp.Flag("disable-extensions", true),
		chromedp.WindowSize(1280, 1000),
	)
	if a.ua != "" {
		opts = append(opts, chromedp.UserAgent(a.ua))
	}
	path := a.cfg.ChromePath
	if path == "" {
		path = findBrowser()
	}
	if path != "" {
		opts = append(opts, chromedp.ExecPath(path))
	}
	a.alloc, a.cancelA = chromedp.NewExecAllocator(context.Background(), opts...)
	a.brCtx, a.cancelB = chromedp.NewContext(a.alloc)

	// Start the browser now, on brCtx *directly*, so the tab is owned by brCtx
	// (cancelB) and survives the per-query timeout contexts. If the browser were
	// instead created lazily by the first query's navigate, the tab would be
	// tied to that query's context — and cancelling it when the query finished
	// would close the tab, breaking the next query with "context canceled".
	// A goroutine + timeout guards startup without tying the tab to a
	// cancellable child of brCtx.
	errc := make(chan error, 1)
	go func() { errc <- chromedp.Run(a.brCtx) }()
	select {
	case err := <-errc:
		if err != nil {
			a.cancelB()
			a.cancelA()
			a.started = false
			return fmt.Errorf("could not start browser (is Chrome/Edge/Chromium installed?): %w", err)
		}
	case <-ctx.Done():
		a.cancelB()
		a.cancelA()
		a.started = false
		return fmt.Errorf("browser launch abandoned: %w", ctx.Err())
	case <-time.After(45 * time.Second):
		a.cancelB()
		a.cancelA()
		a.started = false
		return fmt.Errorf("browser did not start within 45s")
	}
	a.started = true
	return nil
}

// Search runs one query, self-healing the browser if it gets wedged: after two
// consecutive failures it tears the browser down so the next query relaunches a
// fresh one. This recovers automatically from a stuck/orphaned browser (e.g.
// after the machine was under load) instead of failing every query thereafter.
func (a *browserAdapter) Search(ctx context.Context, query string) (Result, error) {
	res, err := a.searchOnce(ctx, query)
	a.mu.Lock()
	switch {
	case errors.Is(err, context.Canceled):
		// The caller cancelled (Stop, Close, a config save) — that says
		// nothing about the browser's health, and counting it would let two
		// user actions in a row tear down and relaunch a working browser.
	case err != nil:
		a.failStreak++
		if a.failStreak >= 2 && a.started {
			a.teardownLocked() // next Search re-launches a clean browser
		}
	default:
		a.failStreak = 0
	}
	a.mu.Unlock()
	return res, err
}

func (a *browserAdapter) searchOnce(ctx context.Context, query string) (Result, error) {
	if err := a.ensure(ctx); err != nil {
		return Result{Query: query}, err
	}

	target := strings.ReplaceAll(a.cfg.URL, "{query}", url.QueryEscape(query))

	a.mu.Lock()
	brCtx := a.brCtx
	a.mu.Unlock()

	// The query reuses the long-lived warm tab (kept ready between queries so the
	// Blazor app stays bootstrapped and results render fully). The runner gives
	// generation and the search independent time budgets, so a slow model can no
	// longer cancel this search mid-flight and leave the tab in a bad state.
	// The browser context gets a little slack beyond the render deadline so
	// that, when the poll below gives up, the final extraction still has a live
	// context to run on — otherwise a zero-result page would surface as
	// "context deadline exceeded" instead of a clean zero-result.
	timeout := time.Duration(a.cfg.TimeoutSeconds) * time.Second
	tctx, cancel := context.WithTimeout(brCtx, timeout+5*time.Second)
	defer cancel()
	// Also respect the caller's context (loop shutdown / overall bound).
	tctx, cancel2 := mergeDone(tctx, ctx)
	defer cancel2()

	start := time.Now()

	// Start navigation WITHOUT waiting for the full page "load" event. Search
	// sites like timpi.com load ad/analytics scripts that can hang, so waiting
	// for "load" (which chromedp.Navigate does) would time out even though the
	// results themselves have already rendered. We fire the navigation and then
	// poll for the results below.
	if err := chromedp.Run(tctx,
		chromedp.ActionFunc(func(c context.Context) error {
			_, _, errText, _, err := page.Navigate(target).Do(c)
			if err != nil {
				return err
			}
			if errText != "" {
				return fmt.Errorf("%s", errText)
			}
			return nil
		}),
		chromedp.Sleep(1500*time.Millisecond),
		chromedp.ActionFunc(func(c context.Context) error {
			if a.cfg.ConsentSelector != "" {
				_ = chromedp.Run(c, chromedp.Evaluate(consentJS(a.cfg.ConsentSelector), nil))
			}
			return nil
		}),
	); err != nil {
		return Result{Query: query, LatencyMS: time.Since(start).Milliseconds()}, fmt.Errorf("browser: navigate failed: %w", err)
	}

	// Poll until results have rendered AND the count has stopped growing, so we
	// scrape the full result set rather than catching the page mid-render (which
	// can otherwise return just the first item). The count must be stable across
	// two consecutive reads (~1s) before we proceed.
	itemSel := a.cfg.ItemSelector
	emptySel := a.cfg.EmptySelector
	var count, stableFor, emptyFor int
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var c int
		if err := chromedp.Run(tctx, chromedp.Evaluate(countJS(itemSel), &c)); err != nil {
			return Result{Query: query, LatencyMS: time.Since(start).Milliseconds()}, fmt.Errorf("browser: %w", err)
		}
		if c > 0 && c == count {
			if stableFor++; stableFor >= 2 {
				break
			}
		} else {
			stableFor = 0
		}
		// A rendered "no results" marker means the search finished empty — stop
		// waiting once it has been visible on two consecutive reads (~1s), rather
		// than burning the whole render timeout.
		if c == 0 && emptySel != "" {
			var e int
			if err := chromedp.Run(tctx, chromedp.Evaluate(countJS(emptySel), &e)); err == nil && e > 0 {
				if emptyFor++; emptyFor >= 2 {
					return Result{Query: query, Status: 200, LatencyMS: time.Since(start).Milliseconds(),
						Note: "page reported no results for this query"}, nil
				}
			} else {
				emptyFor = 0
			}
		} else {
			emptyFor = 0
		}
		count = c
		select {
		case <-tctx.Done():
			return Result{Query: query, LatencyMS: time.Since(start).Milliseconds()}, tctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}

	latency := time.Since(start).Milliseconds()

	// Extract structured results.
	var raw string
	if err := chromedp.Run(tctx, chromedp.Evaluate(extractJS(itemSel, a.cfg.TitleSelector, a.cfg.SnippetSelector), &raw)); err != nil {
		return Result{Query: query, LatencyMS: latency}, fmt.Errorf("browser: extract failed: %w", err)
	}
	var items []Item
	if raw != "" && raw != "null" {
		if uerr := json.Unmarshal([]byte(raw), &items); uerr != nil {
			// Malformed extraction (e.g. a bad selector) — surface it distinctly
			// from a genuine zero-result page.
			return Result{Query: query, Status: 200, LatencyMS: latency,
				Note: "could not parse scraped results — check the item/title selectors"}, nil
		}
	}

	res := Result{Query: query, Status: 200, Count: len(items), Items: items, LatencyMS: latency}
	if len(items) == 0 {
		res.Note = "no results rendered in the page — the query may have zero results, or the selectors need updating"
	}
	return res, nil
}

// Close shuts down the browser and permanently retires the adapter.
func (a *browserAdapter) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	if !a.started {
		return nil
	}
	a.teardownLocked()
	return nil
}

// mergeDone returns a context that is cancelled when either parent or other is
// done, so browser work respects both the per-query timeout and loop shutdown.
func mergeDone(parent, other context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := make(chan struct{})
	go func() {
		select {
		case <-other.Done():
			cancel()
		case <-ctx.Done(): // parent timeout fired — drain promptly
		case <-stop:
		}
	}()
	return ctx, func() { close(stop); cancel() }
}

// findBrowser locates an installed Chrome/Edge/Chromium. It returns "" if none
// is found, in which case chromedp's own detection is used as a fallback.
func findBrowser() string {
	// Try PATH first (covers Linux/macOS and Chrome-on-PATH on Windows).
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome", "msedge"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	// Standard install locations per OS.
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		pf := os.Getenv("ProgramFiles")
		pfx86 := os.Getenv("ProgramFiles(x86)")
		local := os.Getenv("LocalAppData")
		for _, base := range []string{pf, pfx86, local} {
			if base == "" {
				continue
			}
			candidates = append(candidates,
				filepath.Join(base, `Google\Chrome\Application\chrome.exe`),
				filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`),
			)
		}
	case "darwin":
		candidates = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
		}
	default:
		candidates = []string{
			"/usr/bin/google-chrome", "/usr/bin/chromium", "/usr/bin/chromium-browser",
			"/snap/bin/chromium", "/usr/bin/microsoft-edge",
		}
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}

func consentJS(sel string) string {
	return fmt.Sprintf(`(function(){try{var b=document.querySelector(%q);if(b)b.click();}catch(e){}})()`, sel)
}

func countJS(item string) string {
	return fmt.Sprintf(`document.querySelectorAll(%q).length`, item)
}

func extractJS(item, title, snippet string) string {
	return fmt.Sprintf(`(function(){
		var out=[];
		document.querySelectorAll(%q).forEach(function(card){
			var a=card.querySelector(%q);
			var d=%q?card.querySelector(%q):null;
			if(!a) return;
			out.push({
				title:(a.innerText||'').trim().slice(0,300),
				url:a.href||'',
				snippet:d?(d.innerText||'').trim().slice(0,500):''
			});
		});
		return JSON.stringify(out);
	})()`, item, title, snippet, snippet)
}
