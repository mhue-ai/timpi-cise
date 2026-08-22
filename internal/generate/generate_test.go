package generate

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mhue-ai/timpi-cise/internal/config"
)

func gen(mode string) *Generator {
	c := config.Default().Generation
	c.Mode = mode
	c.Source = config.SourceBuiltin
	c.LLM.Enabled = false // exercise the built-in CPU generator only (no model server)
	return New(c, nil)
}

func TestGeneratorsProduceValidQueries(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{config.GenTerms, config.GenPhrases, config.GenQuestions, config.GenRealistic} {
		g := gen(mode)
		for i := 0; i < 30; i++ {
			q := g.Next(ctx)
			if strings.TrimSpace(q.Text) == "" {
				t.Errorf("%s produced empty query", mode)
			}
			switch q.Kind {
			case config.GenTerms, config.GenPhrases, config.GenQuestions:
			default:
				t.Errorf("%s produced invalid kind %q", mode, q.Kind)
			}
		}
	}
}

func TestMixedRotatesKinds(t *testing.T) {
	g := gen(config.GenMixed)
	seen := map[string]bool{}
	for i := 0; i < 30; i++ {
		seen[g.Next(context.Background()).Kind] = true
	}
	for _, k := range []string{config.GenTerms, config.GenPhrases, config.GenQuestions} {
		if !seen[k] {
			t.Errorf("mixed mode never produced %q", k)
		}
	}
}

func TestRealisticDrawsFromCorpus(t *testing.T) {
	g := gen(config.GenRealistic)
	set := map[string]bool{}
	for _, q := range realisticQueries {
		set[q] = true
	}
	for i := 0; i < 50; i++ {
		if !set[g.Next(context.Background()).Text] {
			t.Fatal("realistic produced a query not in the corpus")
		}
	}
}

func TestZipfHeadBias(t *testing.T) {
	g := gen(config.GenRealistic)
	n := len(realisticQueries)
	var headHalf int
	const trials = 4000
	for i := 0; i < trials; i++ {
		if g.zipfIndex(n) < n/2 {
			headHalf++
		}
	}
	// Head-weighted sampling should put well over half of draws in the first
	// half of the corpus (uniform would be ~50%).
	if headHalf < trials*65/100 {
		t.Errorf("head bias too weak: %d/%d in head half", headHalf, trials)
	}
}

func TestWildGeneration(t *testing.T) {
	ctx := context.Background()
	c := config.Default().Generation
	c.Mode = config.GenMixed
	c.Source = config.SourceBuiltin
	c.Wild = true
	c.LLM.Enabled = false
	g := New(c, nil)

	kinds := map[string]bool{}
	for i := 0; i < 12; i++ {
		q := g.Next(ctx)
		if strings.TrimSpace(q.Text) == "" {
			t.Fatal("wild mode produced an empty query")
		}
		if q.Source != SourceCPU {
			t.Fatalf("wild CPU query has source %q, want %q", q.Source, SourceCPU)
		}
		kinds[q.Kind] = true
		if q.Kind == config.GenQuestions && len(strings.Fields(q.Text)) < 15 {
			t.Errorf("wild question is not long/elaborate: %q", q.Text)
		}
	}
	if len(kinds) != 3 {
		t.Errorf("wild mixed rotation produced kinds %v, want all three", kinds)
	}

	// Wild overrides the realistic corpus: realistic + wild must rotate through
	// the wild generators instead of drawing everyday realistic queries.
	c.Mode = config.GenRealistic
	g = New(c, nil)
	q := g.Next(ctx)
	if q.Source != SourceCPU || strings.TrimSpace(q.Text) == "" {
		t.Fatalf("wild realistic override produced %+v", q)
	}
}

func TestTruncRunesKeepsValidUTF8(t *testing.T) {
	// 100 three-byte runes = 300 bytes; a 200-byte cap lands mid-rune and must
	// back up to a rune boundary instead of emitting invalid UTF-8.
	in := strings.Repeat("€", 100)
	out := sanitizeOneLine(in, 200)
	if !utf8.ValidString(out) {
		t.Fatalf("sanitizeOneLine produced invalid UTF-8: %q", out)
	}
	if len(out) == 0 || len(out) > 200 {
		t.Fatalf("unexpected truncation length %d", len(out))
	}
}

func TestSanitizeOneLine(t *testing.T) {
	cases := map[string]string{
		"  hello world  ":       "hello world",
		"\"quoted\"":            "quoted",
		"1. first line\nsecond": "first line",
		"- bullet":              "bullet",
		// Reasoning-model output: the visible <think> block (terminated or cut
		// off by the token budget) and leading blank lines must not make a real
		// answer sanitize to "" (which silently falls back to the CPU generator).
		"<think>\nhmm, the user wants a question.\n</think>\n\nhow do solar panels work": "how do solar panels work",
		"\n\nbest hiking trails":                          "best hiking trails",
		"<think>\nstill thinking when the budget ran out": "",
	}
	for in, want := range cases {
		if got := sanitizeOneLine(in, 200); got != want {
			t.Errorf("sanitizeOneLine(%q) = %q, want %q", in, got, want)
		}
	}
}

// flakyLLM fails with errOnlyReasoning once, then answers — the observed
// behavior of reasoning models that occasionally think past their budget.
type flakyLLM struct{ calls int }

func (f *flakyLLM) complete(_ context.Context, _ string, _ int) (string, error) {
	f.calls++
	if f.calls == 1 {
		return "", fmt.Errorf("llm: %w", errOnlyReasoning)
	}
	return "how do tides interact with coastal aquifers", nil
}

func TestFromModelRetriesAfterReasoningOnlyReply(t *testing.T) {
	c := config.Default().Generation
	c.LLM.Enabled = true
	c.LLM.Kinds.Questions = true
	g := New(c, nil)
	f := &flakyLLM{}
	g.llm = f

	text, src := g.question(context.Background())
	if src != SourceLLM || text != "how do tides interact with coastal aquifers" {
		t.Fatalf("got (%q, %s), want the model answer on retry", text, src)
	}
	if f.calls != 2 {
		t.Fatalf("model called %d times, want 2 (one retry)", f.calls)
	}
}
