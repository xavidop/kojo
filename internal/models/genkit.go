package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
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

	// azureCredential replaces Microsoft Entra ID's DefaultAzureCredential
	// in tests.
	azureCredential azcore.TokenCredential
}

// gateway is the Genkit-backed Gateway.
type gateway struct {
	g        *genkit.Genkit
	cfg      config.Models
	log      *slog.Logger
	mode     string // embedded, replay, or the external gateway URL
	replay   bool
	external bool
	// providers are the provider plugins that were initialized, by kōjō's
	// provider name; missing says why each other provider was not.
	providers map[string]*provider
	missing   map[string]string
	// configured are the providers kojo.yaml has settings for. Doctor
	// checks them even when no tier uses them.
	configured map[string]bool

	mu   sync.Mutex
	next map[string]time.Time // per-tier rate limit: earliest next call

	defineMu sync.Mutex // serializes registering models with Genkit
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
	gwy := &gateway{cfg: cfg, log: log, providers: map[string]*provider{}, missing: map[string]string{},
		configured: map[string]bool{}, next: map[string]time.Time{}}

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
		plugins = gwy.embedded(ctx, cfg.Providers, getenv, o.azureCredential)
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

// embedded sets up the providers of the embedded gateway: each one whose
// key or settings resolve, from kojo.yaml or the environment. A provider
// that does not is left out with the reason, which a call to one of its
// models and doctor report. Ollama needs nothing and is always set up; it
// is only contacted when a tier uses it.
func (g *gateway) embedded(ctx context.Context, p config.Providers, getenv func(string) string, azureCred azcore.TokenCredential) []api.Plugin {
	var plugins []api.Plugin
	// configured says whether kojo.yaml has settings for the provider, as
	// opposed to the environment alone.
	add := func(name string, configured bool, plugin api.Plugin, prov *provider, reason string) {
		g.configured[name] = configured
		if plugin == nil {
			g.missing[name] = reason
			return
		}
		plugins = append(plugins, plugin)
		g.providers[name] = prov
	}
	// key returns the configured value, or else the first environment
	// variable that is set, and where it came from.
	key := func(configured string, envs ...string) (string, string) {
		if configured != "" {
			return configured, "kojo.yaml"
		}
		for _, e := range envs {
			if v := getenv(e); v != "" {
				return v, e
			}
		}
		return "", ""
	}
	keyed := func(source string) *provider {
		return &provider{credentials: func(context.Context) (string, error) {
			return "an API key from " + source, nil
		}}
	}
	const noKey = "has no API key configured"

	if k, src := key(p.Anthropic.APIKey, "ANTHROPIC_API_KEY"); k != "" {
		add("anthropic", p.Anthropic.APIKey != "", &anthropic.Anthropic{APIKey: k}, keyed(src), "")
	} else {
		add("anthropic", false, nil, nil, noKey)
	}

	oaiKey, oaiSrc := key(p.OpenAI.APIKey, "OPENAI_API_KEY")
	oaiBase, _ := key(p.OpenAI.BaseURL, "OPENAI_BASE_URL")
	if oaiKey != "" || oaiBase != "" {
		plugin := &openai.OpenAI{APIKey: oaiKey}
		if oaiBase != "" {
			plugin.Opts = append(plugin.Opts, option.WithBaseURL(oaiBase))
		}
		prov := keyed(oaiSrc)
		if oaiKey == "" {
			plugin.APIKey = "none"
			plugin.Opts = append(plugin.Opts, option.WithHeaderDel("Authorization"))
			prov.credentials = func(context.Context) (string, error) {
				return "no API key: requests to the base URL carry no Authorization header", nil
			}
		}
		add("openai", p.OpenAI != (config.OpenAI{}), plugin, prov, "")
	} else {
		add("openai", false, nil, nil, noKey)
	}

	if k, src := key(p.GoogleAI.APIKey, "GEMINI_API_KEY", "GOOGLE_API_KEY"); k != "" {
		// v1beta, what Genkit's plugin is written against: since 1.78 the
		// genai SDK defaults to v1, where some models and features are
		// missing.
		add("googleai", p.GoogleAI.APIKey != "", &googlegenai.GoogleAI{APIKey: k, APIVersion: "v1beta"}, keyed(src), "")
	} else {
		add("googleai", false, nil, nil, noKey)
	}

	plugin, prov, reason := newVertexAI(p.VertexAI, getenv)
	add("vertexai", p.VertexAI != (config.VertexAI{}), plugin, prov, reason)
	plugin, prov, reason = newAzure(p.Azure, getenv, azureCred)
	add("azure", p.Azure != (config.Azure{}), plugin, prov, reason)
	plugin, prov, reason = newBedrock(ctx, p.Bedrock, getenv)
	add("bedrock", p.Bedrock != (config.Bedrock{}), plugin, prov, reason)

	if k, src := key(p.OpenRouter.APIKey, "OPENROUTER_API_KEY"); k != "" {
		add("openrouter", p.OpenRouter.APIKey != "", &openrouter.OpenRouter{APIKey: k}, keyed(src), "")
	} else {
		add("openrouter", false, nil, nil, noKey)
	}

	// The loader defaults the URL, so whether it was configured is not known.
	add("ollama", false, &ollama.Ollama{ServerAddress: p.Ollama.URL}, &provider{}, "")
	return plugins
}

// Mode implements Gateway.
func (g *gateway) Mode() string { return g.mode }

// candidate is one model to try for a tier.
type candidate struct {
	name  string // provider/model, which is also Genkit's name of the model
	price *config.Price
	// provider and model register the model with a plugin that needs that.
	provider *provider
	model    string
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
		c, err := g.candidate(r)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		c.price = t.Price
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("models: tier %q has no usable model: %w", tier, errors.Join(errs...))
	}
	return out, nil
}

// candidate resolves one model reference, without a price.
func (g *gateway) candidate(r config.ModelRef) (candidate, error) {
	if g.external {
		// An external gateway routes on the model name alone.
		return candidate{name: "openai/" + r.Model}, nil
	}
	prov, ok := g.providers[r.Provider]
	if !ok {
		return candidate{}, g.unusable(r.Provider, r.Model)
	}
	return candidate{name: r.Provider + "/" + r.Model, provider: prov, model: r.Model}, nil
}

// unusable says why a provider's model cannot be called.
func (g *gateway) unusable(provider, model string) error {
	reason, ok := g.missing[provider]
	if !ok {
		reason = "is not a provider of the embedded gateway (one of " + strings.Join(config.ModelProviders, ", ") + ")"
	}
	return fmt.Errorf("provider %s %s (model %s)", provider, reason, model)
}

// define registers a candidate's model, or an embedder, with its plugin
// when the plugin cannot resolve names itself.
func (g *gateway) define(prov *provider, model string, embedder bool) (err error) {
	if prov == nil {
		return nil
	}
	fn := prov.defineModel
	if embedder {
		fn = prov.defineEmbedder
	}
	if fn == nil {
		return nil
	}
	g.defineMu.Lock()
	defer g.defineMu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("registering %s with its plugin: %v", model, r)
		}
	}()
	fn(g.g, model)
	return nil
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
		out, err := g.call(ctx, c, req, msgs)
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
		return out, nil
	}
	return nil, fmt.Errorf("models: tier %s: %w", req.Tier, errors.Join(errs...))
}

// call sends a request to one model.
func (g *gateway) call(ctx context.Context, c candidate, req Request, msgs []*ai.Message) (*Response, error) {
	if err := g.define(c.provider, c.model, false); err != nil {
		return nil, err
	}
	opts := []ai.GenerateOption{
		ai.WithModelName(c.name),
		ai.WithMessages(msgs...),
		// Tool calls come back to the caller, which runs them itself and
		// records each one as a step of the session.
		ai.WithReturnToolRequests(true),
	}
	if req.System != "" {
		// Generate sends this text as written; it is not compiled as a
		// template, so braces in a skill's instructions need no escaping.
		opts = append(opts, ai.WithSystem(req.System))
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
		return nil, err
	}
	out := &Response{Model: c.name, Message: fromGenkit(resp.Message)}
	if u := resp.Usage; u != nil {
		out.TokensIn, out.TokensOut = int64(u.InputTokens), int64(u.OutputTokens)
	}
	out.CostUSD = Cost(c.price, out.TokensIn, out.TokensOut)
	return out, nil
}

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
	c, err := g.candidate(*e)
	if err != nil {
		return nil, fmt.Errorf("models: embedder: %w", err)
	}
	if err := g.define(c.provider, c.model, true); err != nil {
		return nil, fmt.Errorf("models: embedder: %w", err)
	}
	resp, err := genkit.Embed(ctx, g.g, ai.WithEmbedderName(c.name), ai.WithTextDocs(texts...))
	if err != nil {
		return nil, fmt.Errorf("models: embed with %s: %w", c.name, err)
	}
	if len(resp.Embeddings) != len(texts) {
		return nil, fmt.Errorf("models: embedder %s returned %d vectors for %d texts", c.name, len(resp.Embeddings), len(texts))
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

// CheckProviders implements Gateway.
func (g *gateway) CheckProviders(ctx context.Context, settings config.ModelSettings) []ProviderCheck {
	if g.replay || g.external {
		return nil
	}
	// The first model of each provider, in tier order, a tier's model
	// before its fallbacks: one call per provider is enough to know that
	// its credentials work, and a provider used only as a fallback is
	// checked too.
	chat := map[string]string{}
	note := func(r config.ModelRef) {
		if _, ok := chat[r.Provider]; !ok && r.Provider != "" {
			chat[r.Provider] = r.Model
		}
	}
	tiers := make([]string, 0, len(settings.Tiers))
	for name := range settings.Tiers {
		tiers = append(tiers, name)
	}
	sort.Strings(tiers)
	for _, name := range tiers {
		t := settings.Tiers[name]
		note(config.ModelRef{Provider: t.Provider, Model: t.Model})
		for _, f := range t.Fallbacks {
			note(f)
		}
	}
	embed := ""
	if e := g.cfg.Embedder; e != nil {
		embed = e.Provider
	}
	var names []string
	for _, name := range config.ModelProviders {
		if _, used := chat[name]; used || name == embed || g.configured[name] {
			names = append(names, name)
		}
	}
	var unknown []string
	for name := range chat {
		if !slices.Contains(config.ModelProviders, name) {
			unknown = append(unknown, name)
		}
	}
	sort.Strings(unknown)
	names = append(names, unknown...)

	var out []ProviderCheck
	for _, name := range names {
		pctx, cancel := context.WithTimeout(ctx, providerCheckTimeout)
		out = append(out, g.checkProvider(pctx, name, chat, embed))
		cancel()
	}
	return out
}

// providerCheckTimeout bounds the check of one provider.
const providerCheckTimeout = 60 * time.Second

// checkProvider checks one provider: its credentials, then its first chat
// model, or the embedder when that is all the provider serves.
func (g *gateway) checkProvider(ctx context.Context, name string, chat map[string]string, embed string) ProviderCheck {
	model, usedForChat := chat[name]
	check := ProviderCheck{Provider: name, Used: usedForChat || name == embed}
	if !usedForChat && name == embed {
		model = g.cfg.Embedder.Model
	}
	prov, ok := g.providers[name]
	if !ok {
		check.Err = g.unusable(name, model)
		return check
	}
	creds := "no credentials needed"
	if prov.credentials != nil {
		var err error
		if creds, err = prov.credentials(ctx); err != nil {
			check.Err = fmt.Errorf("credentials do not resolve: %w", err)
			return check
		}
	}
	switch {
	case usedForChat:
		c, err := g.candidate(config.ModelRef{Provider: name, Model: model})
		if err != nil {
			check.Err = err
			return check
		}
		resp, err := g.call(ctx, c, Request{Purpose: "doctor"}, []*ai.Message{ai.NewUserTextMessage("Reply with the word OK.")})
		switch {
		case err != nil:
			check.Err = fmt.Errorf("%s; %s does not answer: %w", creds, model, err)
		case strings.TrimSpace(resp.Message.Text) == "":
			check.Err = fmt.Errorf("%s; %s answered with no text", creds, model)
		default:
			check.Detail = fmt.Sprintf("%s; %s answers", creds, model)
		}
	case name == embed:
		if _, err := g.Embed(ctx, []string{"OK"}); err != nil {
			check.Err = fmt.Errorf("%s; embedder %s does not answer: %w", creds, model, err)
		} else {
			check.Detail = fmt.Sprintf("%s; embedder %s answers", creds, model)
		}
	default:
		check.Detail = creds + "; no tier and no embedder uses it"
	}
	return check
}
