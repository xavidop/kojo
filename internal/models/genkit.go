package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/firebase/genkit/go/ai"
	"github.com/firebase/genkit/go/core/api"
	"github.com/firebase/genkit/go/genkit"
	"github.com/firebase/genkit/go/plugins/anthropic"
	"github.com/firebase/genkit/go/plugins/compat_oai/openai"
	"github.com/firebase/genkit/go/plugins/compat_oai/openrouter"
	"github.com/firebase/genkit/go/plugins/googlegenai"
	"github.com/firebase/genkit/go/plugins/ollama"
	"github.com/openai/openai-go/option"

	"github.com/xavidop/kojo/internal/config"
)

// Options configure New.
type Options struct {
	Config config.Models
	Logger *slog.Logger
	// Getenv reads the environment. Default os.Getenv.
	Getenv func(string) string
}

// gateway is the Genkit-backed Gateway.
type gateway struct {
	g        *genkit.Genkit
	cfg      config.Models
	log      *slog.Logger
	mode     string // embedded, replay, or the external gateway URL
	replay   bool
	external bool
	loaded   map[string]bool // provider plugins that were initialized

	mu   sync.Mutex
	next map[string]time.Time // per-tier rate limit: earliest next call
}

// New builds the gateway from the deployment config.
//
// With models.recordings set (or the mock provider) it replays recorded
// responses and needs no network or keys; KOJO_LIVE_MODELS=1 switches a
// recordings setup to the real providers. With KOJO_RECORD=1 on top, live
// responses are written to the recordings directory.
func New(ctx context.Context, o Options) (gw Gateway, err error) {
	getenv := o.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	cfg := o.Config
	mock := false
	for _, t := range cfg.Tiers {
		mock = mock || t.Provider == "mock"
	}
	live := getenv("KOJO_LIVE_MODELS") == "1"
	gwy := &gateway{cfg: cfg, log: log, loaded: map[string]bool{}, next: map[string]time.Time{}}

	var plugins []api.Plugin
	switch {
	case mock || (cfg.Recordings != "" && !live):
		recs, err := LoadRecordings(cfg.Recordings)
		if err != nil {
			return nil, err
		}
		gwy.replay, gwy.mode = true, "replay"
		plugins = append(plugins, &mockPlugin{recordings: recs})
		log.Warn("model gateway replays recorded responses: no real model is called", "recordings", cfg.Recordings, "count", len(recs))
	case cfg.Gateway != "" && cfg.Gateway != "embedded":
		key := cfg.GatewayAPIKey
		p := &openai.OpenAI{Opts: []option.RequestOption{option.WithBaseURL(cfg.Gateway)}}
		if key == "" {
			// The plugin refuses an empty key: give it one, and send none.
			key = "none"
			p.Opts = append(p.Opts, option.WithHeaderDel("Authorization"))
		}
		p.APIKey = key
		plugins = append(plugins, p)
		gwy.external, gwy.mode = true, cfg.Gateway
	default:
		gwy.mode = "embedded"
		key := func(configured string, envs ...string) string {
			if configured != "" {
				return configured
			}
			for _, e := range envs {
				if v := getenv(e); v != "" {
					return v
				}
			}
			return ""
		}
		if k := key(cfg.Providers.Anthropic.APIKey, "ANTHROPIC_API_KEY"); k != "" {
			plugins = append(plugins, &anthropic.Anthropic{APIKey: k})
			gwy.loaded["anthropic"] = true
		}
		oaiKey, oaiBase := key(cfg.Providers.OpenAI.APIKey, "OPENAI_API_KEY"), key(cfg.Providers.OpenAI.BaseURL, "OPENAI_BASE_URL")
		if oaiKey != "" || oaiBase != "" {
			p := &openai.OpenAI{APIKey: oaiKey}
			if oaiBase != "" {
				p.Opts = append(p.Opts, option.WithBaseURL(oaiBase))
			}
			if oaiKey == "" {
				p.APIKey = "none"
				p.Opts = append(p.Opts, option.WithHeaderDel("Authorization"))
			}
			plugins = append(plugins, p)
			gwy.loaded["openai"] = true
		}
		if k := key(cfg.Providers.GoogleAI.APIKey, "GEMINI_API_KEY", "GOOGLE_API_KEY"); k != "" {
			// v1beta, what Genkit's plugin is written against: since 1.78 the
			// genai SDK defaults to v1, where some models and features are
			// missing.
			plugins = append(plugins, &googlegenai.GoogleAI{APIKey: k, APIVersion: "v1beta"})
			gwy.loaded["googleai"] = true
		}
		if k := key(cfg.Providers.OpenRouter.APIKey, "OPENROUTER_API_KEY"); k != "" {
			plugins = append(plugins, &openrouter.OpenRouter{APIKey: k})
			gwy.loaded["openrouter"] = true
		}
		// Ollama needs no key; it is only contacted when a tier uses it.
		plugins = append(plugins, &ollama.Ollama{ServerAddress: cfg.Providers.Ollama.URL})
		gwy.loaded["ollama"] = true
	}

	// A provider plugin panics at init on a bad setting: report it instead.
	defer func() {
		if r := recover(); r != nil {
			gw, err = nil, fmt.Errorf("models: initializing the model gateway: %v", r)
		}
	}()
	gwy.g = genkit.Init(ctx, genkit.WithPlugins(plugins...))

	if getenv("KOJO_RECORD") == "1" && !gwy.replay && cfg.Recordings != "" {
		log.Warn("recording model responses", "dir", cfg.Recordings)
		return &recorder{Gateway: gwy, dir: cfg.Recordings}, nil
	}
	return gwy, nil
}

// Mode implements Gateway.
func (g *gateway) Mode() string { return g.mode }

// candidate is one model to try for a tier.
type candidate struct {
	name  string // Genkit model name: provider/model
	price *config.Price
}

func (g *gateway) candidates(s config.ModelSettings, tier string) ([]candidate, error) {
	t, ok := s.Tiers[tier]
	if !ok {
		return nil, fmt.Errorf("models: tier %q is not configured", tier)
	}
	if g.replay {
		return []candidate{{name: mockModel, price: t.Price}}, nil
	}
	refs := append([]config.ModelRef{{Provider: t.Provider, Model: t.Model}}, t.Fallbacks...)
	var out []candidate
	var errs []error
	for _, r := range refs {
		switch {
		case g.external:
			// An external gateway routes on the model name alone.
			out = append(out, candidate{name: "openai/" + r.Model, price: t.Price})
		case !g.loaded[r.Provider]:
			errs = append(errs, fmt.Errorf("provider %s has no API key configured (model %s)", r.Provider, r.Model))
		default:
			out = append(out, candidate{name: r.Provider + "/" + r.Model, price: t.Price})
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("models: tier %q has no usable model: %w", tier, errors.Join(errs...))
	}
	return out, nil
}

// wait applies the tier's requests-per-minute limit.
func (g *gateway) wait(ctx context.Context, s config.ModelSettings, tier string) error {
	rpm := s.Tiers[tier].RequestsPerMinute
	if rpm <= 0 {
		return nil
	}
	interval := time.Minute / time.Duration(rpm)
	g.mu.Lock()
	now := time.Now()
	at := g.next[tier]
	if at.Before(now) {
		at = now
	}
	g.next[tier] = at.Add(interval)
	g.mu.Unlock()
	if d := time.Until(at); d > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
	return nil
}

// Generate implements Gateway.
func (g *gateway) Generate(ctx context.Context, req Request) (*Response, error) {
	cands, err := g.candidates(req.Settings, req.Tier)
	if err != nil {
		return nil, err
	}
	if err := g.wait(ctx, req.Settings, req.Tier); err != nil {
		return nil, err
	}
	msgs, err := toGenkit(req.Messages)
	if err != nil {
		return nil, err
	}
	var errs []error
	for i, c := range cands {
		opts := []ai.GenerateOption{
			ai.WithModelName(c.name),
			ai.WithMessages(msgs...),
			// Tool calls come back to the caller, which runs them itself and
			// records each one as a step of the session.
			ai.WithReturnToolRequests(true),
		}
		if req.System != "" {
			opts = append(opts, ai.WithSystem(escapeTemplate(req.System)))
		}
		for _, t := range req.Tools {
			opts = append(opts, ai.WithTools(toolRef(t)))
		}
		if req.Schema != nil {
			opts = append(opts, ai.WithOutputSchema(req.Schema))
		}
		if g.replay {
			opts = append(opts, ai.WithConfig(map[string]any{"purpose": req.Purpose, "session": req.SessionID}))
		}
		resp, err := genkit.Generate(ctx, g.g, opts...)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.name, err))
			if ctx.Err() != nil {
				break
			}
			if i+1 < len(cands) {
				g.log.Warn("model call failed, trying the tier's fallback", "tier", req.Tier, "model", c.name, "err", err)
			}
			continue
		}
		out := &Response{Model: c.name, Message: fromGenkit(resp.Message)}
		if u := resp.Usage; u != nil {
			out.TokensIn, out.TokensOut = int64(u.InputTokens), int64(u.OutputTokens)
		}
		out.CostUSD = Cost(c.price, out.TokensIn, out.TokensOut)
		return out, nil
	}
	return nil, fmt.Errorf("models: tier %s: %w", req.Tier, errors.Join(errs...))
}

// escapeTemplate keeps Genkit from reading "{{" in a prompt as a template.
func escapeTemplate(s string) string { return strings.ReplaceAll(s, "{{", `\{{`) }

func toolRef(t ToolDef) ai.ToolRef {
	schema := t.Schema
	if schema == nil {
		schema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return ai.NewTool(t.Name, t.Description,
		func(*ai.ToolContext, any) (any, error) {
			return nil, errors.New("tools are executed by the orchestrator, not by the model gateway")
		}, ai.WithInputSchema(schema))
}

func toGenkit(msgs []Message) ([]*ai.Message, error) {
	out := make([]*ai.Message, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case RoleUser:
			out = append(out, ai.NewUserTextMessage(m.Text))
		case RoleModel:
			if len(m.Raw) > 0 {
				var raw ai.Message
				if err := json.Unmarshal(m.Raw, &raw); err == nil && len(raw.Content) > 0 {
					out = append(out, &raw)
					continue
				}
			}
			var parts []*ai.Part
			if m.Text != "" {
				parts = append(parts, ai.NewTextPart(m.Text))
			}
			for _, c := range m.ToolCalls {
				var in any
				if len(c.Input) > 0 {
					if err := json.Unmarshal(c.Input, &in); err != nil {
						return nil, fmt.Errorf("models: tool call %s has invalid input: %w", c.Name, err)
					}
				}
				parts = append(parts, ai.NewToolRequestPart(&ai.ToolRequest{Name: c.Name, Ref: c.ID, Input: in}))
			}
			out = append(out, ai.NewModelMessage(parts...))
		case RoleTool:
			parts := make([]*ai.Part, 0, len(m.ToolResults))
			for _, r := range m.ToolResults {
				var o any
				if len(r.Output) > 0 {
					if err := json.Unmarshal(r.Output, &o); err != nil {
						o = string(r.Output)
					}
				}
				parts = append(parts, ai.NewToolResponsePart(&ai.ToolResponse{Name: r.Name, Ref: r.ID, Output: o}))
			}
			out = append(out, ai.NewMessage(ai.RoleTool, nil, parts...))
		default:
			return nil, fmt.Errorf("models: unknown message role %q", m.Role)
		}
	}
	return out, nil
}

func fromGenkit(m *ai.Message) Message {
	out := Message{Role: RoleModel}
	if m == nil {
		return out
	}
	var text strings.Builder
	for i, p := range m.Content {
		switch {
		case p.IsToolRequest() && p.ToolRequest != nil:
			in, _ := json.Marshal(p.ToolRequest.Input)
			if string(in) == "null" {
				in = []byte("{}")
			}
			id := p.ToolRequest.Ref
			if id == "" {
				// Providers without call IDs (some local models): make one
				// and write it back so the Raw form agrees.
				id = fmt.Sprintf("call_%d", i)
				p.ToolRequest.Ref = id
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: id, Name: p.ToolRequest.Name, Input: in})
		case p.IsText() || p.IsData():
			text.WriteString(p.Text)
		}
	}
	out.Text = text.String()
	if raw, err := json.Marshal(m); err == nil {
		out.Raw = raw
	}
	return out
}

// Embed implements Gateway.
func (g *gateway) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if g.replay {
		out := make([][]float32, len(texts))
		for i, t := range texts {
			out[i] = hashEmbedding(t)
		}
		return out, nil
	}
	e := g.cfg.Embedder
	if e == nil {
		return nil, ErrNoEmbedder
	}
	name := e.Provider + "/" + e.Model
	if g.external {
		name = "openai/" + e.Model
	}
	resp, err := genkit.Embed(ctx, g.g, ai.WithEmbedderName(name), ai.WithTextDocs(texts...))
	if err != nil {
		return nil, fmt.Errorf("models: embed with %s: %w", name, err)
	}
	if len(resp.Embeddings) != len(texts) {
		return nil, fmt.Errorf("models: embedder %s returned %d vectors for %d texts", name, len(resp.Embeddings), len(texts))
	}
	out := make([][]float32, len(texts))
	for i, emb := range resp.Embeddings {
		out[i] = emb.Embedding
	}
	return out, nil
}

// Check implements Gateway.
func (g *gateway) Check(ctx context.Context, settings config.ModelSettings, tier string) error {
	resp, err := g.Generate(ctx, Request{Tier: tier, Settings: settings, Purpose: "doctor",
		Messages: []Message{UserText("Reply with the word OK.")}})
	if err != nil {
		return err
	}
	if strings.TrimSpace(resp.Message.Text) == "" {
		return fmt.Errorf("models: tier %s (%s) answered with no text", tier, resp.Model)
	}
	return nil
}
