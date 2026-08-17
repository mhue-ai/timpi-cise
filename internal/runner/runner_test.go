package runner

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/mhue-ai/timpi-cise/internal/config"
	"github.com/mhue-ai/timpi-cise/internal/metrics"
	"github.com/mhue-ai/timpi-cise/internal/search"
)

// TestConcurrentControl hammers the runner's control surface from many
// goroutines to shake out deadlocks, panics, and (under -race) data races on the
// shared config/state. Dry-run mode keeps it fast and network-free.
func TestConcurrentControl(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	met := metrics.New(10)
	cfg := config.Default()
	cfg.Mode = config.ModeDryRun       // no network/browser during the stress test
	cfg.Generation.LLM.Enabled = false // don't call a model server
	// Disable the results CSV so the test touches no disk.
	cfg.Logging.CSVResults = false
	cfg.Logging.AppLog = false
	r := New(cfg, "", met, logger)
	defer r.Close()

	var wg sync.WaitGroup
	stop := make(chan struct{})

	worker := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					fn()
				}
			}
		}()
	}

	worker(func() { _ = r.Start() })
	worker(func() { r.Stop() })
	worker(func() {
		c := r.Config()
		c.PollSeconds = 60 + int(time.Now().UnixNano()%120)
		c.JitterSeconds = int(time.Now().UnixNano() % 30)
		_ = r.UpdateConfig(c)
	})
	worker(func() { _ = r.Config() })
	worker(func() { _ = r.AdapterName() })
	worker(func() { _ = r.Running() })
	worker(func() { _, _ = r.CSVInfo() })
	worker(func() { _ = met.Snapshot() })

	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// TestFloorSurvivesRestart verifies that toggling Stop/Start cannot squeeze
// extra queries inside the safety floor's window: a recent network query makes
// holdoff() demand the remainder of the floor, while dry-run (which sends
// nothing) is never held back.
func TestFloorSurvivesRestart(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Default()
	cfg.Mode = config.ModePublicWeb
	cfg.Generation.LLM.Enabled = false
	cfg.Logging.CSVResults = false
	cfg.Logging.AppLog = false
	r := New(cfg, "", metrics.New(10), logger)
	defer r.Close()

	// Fresh runner: nothing has been sent, so no holdoff.
	if h := r.holdoff(); h != 0 {
		t.Fatalf("holdoff before any query = %v, want 0", h)
	}

	// Simulate a network query having just run (as step records it).
	r.mu.Lock()
	r.lastNet = time.Now()
	r.mu.Unlock()
	min := time.Duration(config.MinPollSeconds) * time.Second
	if h := r.holdoff(); h <= min-5*time.Second || h > min {
		t.Fatalf("holdoff right after a network query = %v, want ~%v", h, min)
	}

	// Dry-run sends nothing over the network, so it is never held back.
	r.mu.Lock()
	r.cfg.Mode = config.ModeDryRun
	r.mu.Unlock()
	if h := r.holdoff(); h != 0 {
		t.Fatalf("holdoff in dry-run = %v, want 0", h)
	}
}

// TestStopWaitsForLoopExit verifies Stop blocks until the loop goroutine has
// fully drained, so an immediate restart can never overlap two loops.
func TestStopWaitsForLoopExit(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Default()
	cfg.Mode = config.ModeDryRun
	cfg.Generation.LLM.Enabled = false
	cfg.Logging.CSVResults = false
	cfg.Logging.AppLog = false
	r := New(cfg, "", metrics.New(10), logger)
	defer r.Close()

	for i := 0; i < 25; i++ {
		if err := r.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		r.Stop()
		r.mu.Lock()
		if r.done != nil || r.stopCh != nil || r.running {
			r.mu.Unlock()
			t.Fatalf("iteration %d: runner not fully idle after Stop", i)
		}
		r.mu.Unlock()
	}
}

// TestSafetyFloorNotBypassable verifies the 60s minimum poll interval survives
// attempts to set it lower via config, and that nextWait never returns less than
// the floor even on the happy path with zero jitter.
func TestSafetyFloorNotBypassable(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	met := metrics.New(10)
	cfg := config.Default()
	cfg.Mode = config.ModeDryRun
	cfg.Generation.LLM.Enabled = false
	cfg.PollSeconds = 1 // below the floor
	cfg.JitterSeconds = 0
	cfg.Logging.CSVResults = false
	cfg.Logging.AppLog = false
	r := New(cfg, "", met, logger)
	defer r.Close()

	if got := r.Config().PollSeconds; got < config.MinPollSeconds {
		t.Fatalf("config poll interval %d is below floor %d", got, config.MinPollSeconds)
	}

	min := time.Duration(config.MinPollSeconds) * time.Second
	if w := r.nextWait(r.Config(), true, 0); w < min {
		t.Fatalf("nextWait happy-path %v is below floor %v", w, min)
	}
	// A malicious short Retry-After must not shorten the wait below the floor.
	if w := r.nextWait(r.Config(), false, 1*time.Second); w < min {
		t.Fatalf("nextWait with tiny Retry-After %v is below floor %v", w, min)
	}
}

// blockingAdapter parks every Search until its context is cancelled, standing
// in for a query that is in flight when the user presses Stop.
type blockingAdapter struct{ entered chan struct{} }

func (a *blockingAdapter) Search(ctx context.Context, q string) (search.Result, error) {
	select {
	case a.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return search.Result{Query: q}, ctx.Err()
}
func (a *blockingAdapter) Name() string { return "blocking" }

// A step cancelled by Stop is a user action, not a failed query: nothing may
// reach the metrics (where it would pollute failure stats and could fire a
// "things went wrong" alert for pressing a button).
func TestStopMidSearchRecordsNothing(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	met := metrics.New(10)
	cfg := config.Default()
	cfg.Mode = config.ModePublicWeb // non-dry-run so the step takes the real path
	cfg.Generation.LLM.Enabled = false
	cfg.Logging.CSVResults = false
	cfg.Logging.AppLog = false
	r := New(cfg, "", met, logger)
	defer r.Close()

	ad := &blockingAdapter{entered: make(chan struct{}, 1)}
	r.mu.Lock()
	r.adapter = ad
	r.mu.Unlock()

	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ad.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("search was never entered")
	}
	done := make(chan struct{})
	go func() { r.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return while a search was blocked on its context")
	}

	if got := met.Snapshot(); got.Sent != 0 {
		t.Fatalf("a stop-cancelled step must record nothing, got %d sent (%d failed)",
			got.Sent, got.Failed)
	}
}
