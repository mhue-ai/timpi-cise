// Package generate produces search queries. Queries come either from the
// built-in algorithmic generators (word lists + templates + combinatorial
// randomization) or from a user-supplied CSV list. Built-in question generation
// can optionally be augmented by a local (or remote) model server — Ollama or
// any OpenAI-compatible endpoint.
package generate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mhue-ai/timpi-cise/internal/config"
)

// Query is a generated search query plus the kind that produced it.
type Query struct {
	Text string
	Kind string // config.GenTerms | GenPhrases | GenQuestions
	// Source records which generator actually produced the text — SourceLLM
	// when the local model answered, SourceCPU for the built-in generator (and
	// for model fallbacks), SourceCSVList for user-supplied CSV queries.
	Source string
	// MustContain, if set (from a CSV golden-query column), is a substring that
	// must appear in a result for the query's assertion to pass.
	MustContain string
}

// Query sources, surfaced in logs and on the dashboard so it is visible
// whether the local model or the CPU generator produced each query.
const (
	SourceLLM     = "llm"
	SourceCPU     = "cpu"
	SourceCSVList = "csv"
)

// llmClient is a model backend that completes a prompt. The generator builds
// kind-specific prompts and asks the client to complete them.
type llmClient interface {
	complete(ctx context.Context, prompt string, maxTokens int) (string, error)
}

// errOnlyReasoning marks a reply where a reasoning model spent its whole token
// budget "thinking" and produced no visible answer. It is transient — the same
// prompt usually succeeds on a retry — so the generator retries once before
// falling back to the CPU generator.
var errOnlyReasoning = errors.New("model returned only reasoning and no final answer (token budget exhausted while thinking)")

// Generator produces queries according to a configuration.
type Generator struct {
	cfg    config.Generation
	rng    *rand.Rand
	llm    llmClient
	log    *slog.Logger
	rotate int

	// modelWarned suppresses repeat "model unreachable" warnings after the
	// first failure so a down server doesn't flood the log every minute; it is
	// reset once a call succeeds.
	modelWarned bool

	// CSV source state.
	csv    []Query
	csvIdx int
	csvErr error
}

// ListModels queries a model server for the models it has available. provider is
// config.LLMOllama or config.LLMOpenAI; baseURL/apiKey identify the server.
func ListModels(ctx context.Context, provider, baseURL, apiKey string) ([]string, error) {
	switch provider {
	case config.LLMOpenAI:
		return newOpenAIClient(baseURL, "", apiKey).listModels(ctx)
	default:
		return newOllamaClient(baseURL, "").listModels(ctx)
	}
}

// TestPrompt runs one real generation through the configured model server and
// returns the sanitized query it produced. It backs the dashboard's "Test the
// model" button: unlike ListModels this exercises the full completion path —
// prompt, model inference, and answer sanitizing — so it proves queries will
// actually come from the model.
func TestPrompt(ctx context.Context, cfg config.LLM) (string, error) {
	var c llmClient
	switch cfg.Provider {
	case config.LLMOpenAI:
		c = newOpenAIClient(cfg.BaseURL, cfg.Model, cfg.APIKey)
	default:
		c = newOllamaClient(cfg.BaseURL, cfg.Model)
	}
	prompt, maxTok := promptFor(config.GenQuestions, topics[rand.IntN(len(topics))], false)
	out, err := c.complete(ctx, prompt, maxTok)
	if err != nil {
		return "", err
	}
	q := sanitizeOneLine(out, 200)
	if q == "" {
		return "", fmt.Errorf("model replied but the answer sanitized to empty (raw: %s)", snippet(out, 160))
	}
	return q, nil
}

// New builds a Generator. If the CSV source is selected it is loaded eagerly so
// any error is visible immediately (and logged); the optional model client is
// created only when generation is enabled.
func New(cfg config.Generation, log *slog.Logger) *Generator {
	if log == nil {
		log = slog.Default()
	}
	src := rand.NewPCG(rand.Uint64(), rand.Uint64())
	g := &Generator{cfg: cfg, rng: rand.New(src), log: log}

	if cfg.Source == config.SourceCSV {
		q, err := loadCSV(cfg.CSVPath, cfg.Shuffle, g.rng)
		g.csv, g.csvErr = q, err
		if err != nil {
			g.log.Error("could not load CSV term list", "path", cfg.CSVPath, "err", err)
		} else {
			g.log.Info("loaded CSV term list", "path", cfg.CSVPath, "queries", len(q))
		}
	}

	if cfg.LLM.Enabled {
		switch cfg.LLM.Provider {
		case config.LLMOpenAI:
			g.llm = newOpenAIClient(cfg.LLM.BaseURL, cfg.LLM.Model, cfg.LLM.APIKey)
		default:
			g.llm = newOllamaClient(cfg.LLM.BaseURL, cfg.LLM.Model)
		}
		routed := []string{}
		if cfg.LLM.Kinds.Terms {
			routed = append(routed, config.GenTerms)
		}
		if cfg.LLM.Kinds.Phrases {
			routed = append(routed, config.GenPhrases)
		}
		if cfg.LLM.Kinds.Questions {
			routed = append(routed, config.GenQuestions)
		}
		g.log.Info("local model generation enabled",
			"provider", cfg.LLM.Provider, "base_url", cfg.LLM.BaseURL,
			"model", cfg.LLM.Model, "routed_kinds", strings.Join(routed, ","))
		if len(routed) == 0 {
			g.log.Warn("model generation is enabled but no query kinds are routed to it — every query will use the CPU generator")
		}
	}
	return g
}

// CSVCount returns how many queries were loaded from the CSV source (0 if not
// using CSV or if loading failed).
func (g *Generator) CSVCount() int { return len(g.csv) }

// CSVError returns any error from loading the CSV source.
func (g *Generator) CSVError() error { return g.csvErr }

// Next returns the next generated query. ctx bounds any optional model call.
func (g *Generator) Next(ctx context.Context) Query {
	// CSV source takes precedence when it has usable content.
	if g.cfg.Source == config.SourceCSV && len(g.csv) > 0 {
		q := g.csv[g.csvIdx%len(g.csv)]
		g.csvIdx++
		q.Source = SourceCSVList
		return q
	}

	// Wild mode overrides the realistic corpus: its whole point is queries far
	// outside real-world traffic, so realistic falls through to the rotation.
	if g.cfg.Mode == config.GenRealistic && !g.cfg.Wild {
		return g.realistic()
	}

	kind := g.cfg.Mode
	if kind == config.GenRealistic {
		kind = config.GenMixed
	}
	if kind == config.GenMixed {
		kinds := []string{config.GenTerms, config.GenPhrases, config.GenQuestions}
		kind = kinds[g.rotate%len(kinds)]
		g.rotate++
	}
	switch kind {
	case config.GenPhrases:
		text, src := g.phrase(ctx)
		return Query{Text: text, Kind: config.GenPhrases, Source: src}
	case config.GenQuestions:
		text, src := g.question(ctx)
		return Query{Text: text, Kind: config.GenQuestions, Source: src}
	default: // GenTerms and anything unrecognized
		text, src := g.term(ctx)
		return Query{Text: text, Kind: config.GenTerms, Source: src}
	}
}

// realistic returns a query drawn from the curated corpus with head-weighted
// sampling, so common queries recur (like real search traffic) while the long
// tail stays diverse. The kind is inferred from the text.
func (g *Generator) realistic() Query {
	i := g.zipfIndex(len(realisticQueries))
	text := realisticQueries[i]
	return Query{Text: text, Kind: inferKind(text), Source: SourceCPU}
}

// zipfIndex returns an index in [0,n) biased toward 0 (the head). Taking the
// minimum of three uniform draws yields a cheap, monotonically decreasing
// distribution — head items are sampled several times more often than tail
// items, approximating a Zipfian shape without precomputed weights.
func (g *Generator) zipfIndex(n int) int {
	if n <= 1 {
		return 0
	}
	best := g.rng.IntN(n)
	for k := 0; k < 2; k++ {
		if v := g.rng.IntN(n); v < best {
			best = v
		}
	}
	return best
}

// useModel reports whether the given kind should be produced by the model.
func (g *Generator) useModel(kind string) bool {
	if g.llm == nil {
		return false
	}
	switch kind {
	case config.GenTerms:
		return g.cfg.LLM.Kinds.Terms
	case config.GenPhrases:
		return g.cfg.LLM.Kinds.Phrases
	case config.GenQuestions:
		return g.cfg.LLM.Kinds.Questions
	}
	return false
}

// fromModel builds a kind-specific prompt, calls the model, and returns a clean
// one-line result. It returns "" (caller falls back to CPU) on any error, which
// is logged. To avoid flooding the log when a server is down, the failure is
// warned once and then dropped to debug until a call succeeds again.
func (g *Generator) fromModel(ctx context.Context, kind, topic string) string {
	prompt, maxTok := promptFor(kind, topic, g.cfg.Wild)
	maxLen := 200
	if g.cfg.Wild {
		// Wild questions are deliberately long (25-60 words); with non-ASCII a
		// 60-word answer can pass 400 bytes, so leave generous headroom.
		maxLen = 600
	}
	for attempt := 1; ; attempt++ {
		start := time.Now()
		out, err := g.llm.complete(ctx, prompt, maxTok)
		elapsed := time.Since(start).Milliseconds()
		if err != nil {
			// A reasoning model that thought itself out of budget usually
			// succeeds on the next try — retry once before giving up.
			if errors.Is(err, errOnlyReasoning) && attempt == 1 && ctx.Err() == nil {
				g.log.Debug("model spent its whole token budget thinking; retrying once",
					"kind", kind, "model", g.cfg.LLM.Model, "duration_ms", elapsed)
				continue
			}
			if g.modelWarned {
				g.log.Debug("model generation failed; using CPU generator", "kind", kind, "provider", g.cfg.LLM.Provider, "duration_ms", elapsed, "err", err)
			} else {
				g.log.Warn("model generation failed; falling back to CPU generator (further failures logged at debug)",
					"kind", kind, "provider", g.cfg.LLM.Provider, "base_url", g.cfg.LLM.BaseURL, "duration_ms", elapsed, "err", err)
				g.modelWarned = true
			}
			return ""
		}
		res := sanitizeOneLine(out, maxLen)
		if res == "" {
			if attempt == 1 && ctx.Err() == nil {
				g.log.Debug("model returned an empty result; retrying once",
					"kind", kind, "model", g.cfg.LLM.Model, "duration_ms", elapsed, "raw", snippet(out, 160))
				continue
			}
			// Include what the model actually sent — usually a reasoning model
			// whose visible answer was empty (all budget spent "thinking") or
			// wrapped in markup the sanitizer had to discard.
			g.log.Warn("model returned an empty result; using CPU generator",
				"kind", kind, "model", g.cfg.LLM.Model, "duration_ms", elapsed, "raw", snippet(out, 160))
			return ""
		}
		if g.modelWarned {
			g.log.Info("model generation recovered", "provider", g.cfg.LLM.Provider)
			g.modelWarned = false
		}
		g.log.Info("query generated by local model",
			"kind", kind, "model", g.cfg.LLM.Model, "duration_ms", elapsed, "query", res)
		return res
	}
}

// snippet returns s trimmed to roughly n bytes for log output — cut at a rune
// boundary so the result stays valid UTF-8 — with whitespace flattened so the
// log line stays single-line.
func snippet(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "(empty)"
	}
	if len(s) > n {
		return truncRunes(s, n) + "…"
	}
	return s
}

// truncRunes cuts s to at most maxBytes bytes without splitting a UTF-8 rune.
func truncRunes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Token budgets are generous so that *reasoning* models (qwen3, deepseek-r1,
// etc.) have room to finish their hidden "thinking" AND still emit the answer —
// with a small budget they spend it all reasoning and return empty content.
// These are caps: ordinary instruct models stop at their end token well before
// the cap, so a larger budget costs them nothing.
func promptFor(kind, topic string, wild bool) (prompt string, maxTokens int) {
	if wild {
		switch kind {
		case config.GenTerms:
			return fmt.Sprintf(
				"Give ONE exceptionally esoteric, obscure web search term (2-5 words) "+
					"from the same intellectual territory as \"%s\" — the kind of rare, "+
					"scholarly phrase almost nobody searches for. Reply with only the "+
					"term, no punctuation, no quotes.", topic), 2048
		case config.GenPhrases:
			return fmt.Sprintf(
				"Give ONE dense, arcane multi-word search phrase (6-12 words) about an "+
					"obscure corner of \"%s\" — obscure scholarship, contested evidence, "+
					"or a deep technical niche. Reply with only the phrase, no quotes.", topic), 2560
		default: // questions
			return fmt.Sprintf(
				"Generate ONE long, elaborate, highly specific search-engine question "+
					"(25-60 words, multiple clauses) about an exceptionally esoteric "+
					"aspect of \"%s\" — the kind of question a researcher deep in the "+
					"field would type. Reply with only the question, no quotes, no "+
					"preamble.", topic), 4096
		}
	}
	switch kind {
	case config.GenTerms:
		return fmt.Sprintf(
			"Give ONE short web search term (1-3 words) related to \"%s\". "+
				"Reply with only the term, lowercase, no punctuation, no quotes.", topic), 2048
	case config.GenPhrases:
		return fmt.Sprintf(
			"Give ONE natural multi-word search phrase (4-8 words) someone might "+
				"type about \"%s\". Reply with only the phrase, no quotes.", topic), 2048
	default: // questions
		return fmt.Sprintf(
			"Generate ONE realistic, specific search-engine question a curious "+
				"person might type about \"%s\". Reply with only the question, no "+
				"quotes, no preamble.", topic), 3072
	}
}

func (g *Generator) pick(s []string) string { return s[g.rng.IntN(len(s))] }

// pickTopic returns a seed topic for generation — from the esoteric wild
// corpus when wild mode is on, else from the everyday topic list.
func (g *Generator) pickTopic() string {
	if g.cfg.Wild {
		return g.pick(wildTopics)
	}
	return g.pick(topics)
}

// term returns a short generic query and its source. When the model is routed
// for terms and reachable it is used; otherwise the CPU generator produces a
// topic, optionally narrowed by a noun.
func (g *Generator) term(ctx context.Context) (string, string) {
	if g.useModel(config.GenTerms) {
		if t := g.fromModel(ctx, config.GenTerms, g.pickTopic()); t != "" {
			return t, SourceLLM
		}
	}
	if g.cfg.Wild {
		t := g.pick(wildTopics)
		if g.rng.IntN(2) == 0 {
			return t, SourceCPU
		}
		return t + " " + g.pick(wildNouns), SourceCPU
	}
	t := g.pick(topics)
	if g.rng.IntN(2) == 0 {
		return t, SourceCPU
	}
	return t + " " + g.pick(nouns), SourceCPU
}

// phrase returns a multi-word phrase and its source, from the model when routed
// for phrases and reachable, else from a CPU template.
func (g *Generator) phrase(ctx context.Context) (string, string) {
	if g.useModel(config.GenPhrases) {
		if p := g.fromModel(ctx, config.GenPhrases, g.pickTopic()); p != "" {
			return p, SourceLLM
		}
	}
	if g.cfg.Wild {
		adj, topic, noun := g.pick(wildAdjectives), g.pick(wildTopics), g.pick(wildNouns)
		switch g.rng.IntN(4) {
		case 0:
			return adj + " " + topic + " " + noun, SourceCPU
		case 1:
			return "disputed " + noun + " of " + topic, SourceCPU
		case 2:
			return "annotated bibliography of " + adj + " " + topic, SourceCPU
		default:
			return topic + " " + noun + " controversies", SourceCPU
		}
	}
	tmpl := g.pick(phraseTemplates)
	adj := g.pick(adjectives)
	topic := g.pick(topics)
	conn := g.pick(connectors)
	switch strings.Count(tmpl, "%s") {
	case 3:
		return fmt.Sprintf(tmpl, adj, topic, conn), SourceCPU
	case 2:
		return fmt.Sprintf(tmpl, adj, topic), SourceCPU
	default:
		return fmt.Sprintf(tmpl, topic), SourceCPU
	}
}

// question returns a natural-language question and its source, from the model
// when routed for questions and reachable, else from a CPU template.
func (g *Generator) question(ctx context.Context) (string, string) {
	if g.useModel(config.GenQuestions) {
		if q := g.fromModel(ctx, config.GenQuestions, g.pickTopic()); q != "" {
			return q, SourceLLM
		}
	}
	if g.cfg.Wild {
		return fmt.Sprintf(g.pick(wildQuestionTemplates), g.pick(wildTopics)), SourceCPU
	}
	tmpl := g.pick(questionTemplates)
	return fmt.Sprintf(tmpl, g.pick(topics)), SourceCPU
}

// thinkRE matches the visible reasoning block emitted by reasoning models
// (qwen3, deepseek-r1, etc.): "<think>...</think>", possibly unterminated when
// the token budget ran out mid-thought.
var thinkRE = regexp.MustCompile(`(?s)<think>.*?(</think>|$)`)

// sanitizeOneLine trims a model response down to a single clean query line of
// at most maxLen bytes. Reasoning-model output ("<think>...</think>\n\nanswer",
// or answers preceded by blank lines) previously sanitized to "" and silently
// fell back to the CPU generator — so the reasoning markup is stripped and
// leading blank lines are skipped before the first line is taken.
func sanitizeOneLine(s string, maxLen int) string {
	s = thinkRE.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\n\r"); i >= 0 {
		s = s[:i]
	}
	s = strings.Trim(s, "\"'` ")
	// Strip a leading list marker like "1." or "- ".
	s = strings.TrimLeft(s, "-*0123456789. ")
	s = truncRunes(s, maxLen) // rune-safe: never split a multi-byte character
	return strings.TrimSpace(s)
}
