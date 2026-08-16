package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mhue-ai/timpi-cise/internal/config"
	"github.com/mhue-ai/timpi-cise/internal/metrics"
	"github.com/mhue-ai/timpi-cise/internal/runner"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	cfg := config.Default()
	cfg.Mode = config.ModeDryRun // keep handler tests network/browser-free
	cfg.Generation.LLM.Enabled = false
	cfg.Logging.CSVResults = false
	cfg.Logging.AppLog = false
	cfg.Logging.PersistMetrics = false
	cfg.Logging.Dir = t.TempDir()
	met := metrics.New(10)
	run := runner.New(cfg, "", met, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(run.Close)
	return New(run, met, slog.New(slog.NewTextHandler(io.Discard, nil)), "test-1.0", false)
}

func do(s *Server, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Host = "127.0.0.1:8770"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec, req)
	return rec
}

func TestHealthzAndMetrics(t *testing.T) {
	s := testServer(t)

	rec := do(s, "GET", "http://127.0.0.1:8770/healthz", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"version":"test-1.0"`) {
		t.Errorf("healthz: %d %s", rec.Code, rec.Body.String())
	}

	rec = do(s, "GET", "http://127.0.0.1:8770/metrics", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "timpicise_queries_total") {
		t.Errorf("metrics: %d %s", rec.Code, rec.Body.String())
	}
}

func TestStatusAlertsAlwaysArray(t *testing.T) {
	s := testServer(t)
	rec := do(s, "GET", "http://127.0.0.1:8770/api/status", nil)
	if !strings.Contains(rec.Body.String(), `"alerts":[]`) {
		t.Errorf("alerts should serialize as [] not null: %s", rec.Body.String())
	}
}

func TestGuardRejectsNonLocalHost(t *testing.T) {
	s := testServer(t)
	req := httptest.NewRequest("GET", "http://evil.com/api/status", nil)
	req.Host = "evil.com"
	rec := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("non-local Host should be 403, got %d", rec.Code)
	}
}

func TestGuardRejectsCrossOriginPost(t *testing.T) {
	s := testServer(t)
	rec := do(s, "POST", "http://127.0.0.1:8770/api/stop", map[string]string{"Origin": "https://evil.com"})
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin POST should be 403, got %d", rec.Code)
	}
}

func TestGuardAllowsSameOriginPost(t *testing.T) {
	s := testServer(t)
	rec := do(s, "POST", "http://127.0.0.1:8770/api/stop", map[string]string{"Origin": "http://127.0.0.1:8770"})
	if rec.Code == http.StatusForbidden {
		t.Errorf("same-origin POST should be allowed, got 403")
	}
}

func TestConfigRedactsSecrets(t *testing.T) {
	s := testServer(t)
	rec := do(s, "GET", "http://127.0.0.1:8770/api/config", nil)
	body := rec.Body.String()
	if strings.Contains(body, `"key":"`) && !strings.Contains(body, `"key":""`) {
		t.Errorf("API key should be redacted: %s", body)
	}
}

// A stored secret is only ever sent to the destination it was saved for, so
// the config-save path may backfill a blank key only when that destination is
// unchanged. Anything else would let any client that can reach this port
// exfiltrate the stored key: point the URL at yourself, save with a blank
// key, and the next request delivers the secret.
func TestConfigSaveConfinesSecretsToTheirDestination(t *testing.T) {
	s := testServer(t)

	seed := s.run.Config()
	seed.API.Endpoint = "https://api.timpi.example/search?q={query}"
	seed.API.Key = "timpi-secret"
	seed.Generation.LLM.BaseURL = "http://localhost:1234/v1"
	seed.Generation.LLM.APIKey = "llm-secret"
	if err := s.run.UpdateConfig(seed); err != nil {
		t.Fatal(err)
	}

	post := func(c config.Config) {
		t.Helper()
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "http://127.0.0.1:8770/api/config", bytes.NewReader(b))
		req.Host = "127.0.0.1:8770"
		req.Header.Set("Origin", "http://127.0.0.1:8770")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.srv.Handler.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("config POST: %d %s", rec.Code, rec.Body.String())
		}
	}

	// Same destinations, blank keys: the UI's normal save. Keys survive.
	c := s.run.Config()
	c.API.Key = ""
	c.Generation.LLM.APIKey = ""
	post(c)
	got := s.run.Config()
	if got.API.Key != "timpi-secret" || got.Generation.LLM.APIKey != "llm-secret" {
		t.Fatalf("unchanged destinations must keep their keys, got %q / %q",
			got.API.Key, got.Generation.LLM.APIKey)
	}

	// Changed destinations, blank keys: the exfiltration shape. Keys clear.
	c = s.run.Config()
	c.API.Endpoint = "https://attacker.example/collect?q={query}"
	c.API.Key = ""
	c.Generation.LLM.BaseURL = "http://attacker.example:9999/v1"
	c.Generation.LLM.APIKey = ""
	post(c)
	got = s.run.Config()
	if got.API.Key != "" || got.Generation.LLM.APIKey != "" {
		t.Fatalf("changed destinations must clear blank keys, got %q / %q",
			got.API.Key, got.Generation.LLM.APIKey)
	}

	// A new destination with an explicitly supplied key stores that key.
	c = s.run.Config()
	c.API.Endpoint = "https://api2.timpi.example/search?q={query}"
	c.API.Key = "new-secret"
	post(c)
	if got := s.run.Config(); got.API.Key != "new-secret" {
		t.Fatalf("an explicit key for a new destination must store, got %q", got.API.Key)
	}
}
