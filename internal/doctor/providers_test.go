package doctor_test

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/models/modelstest"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// Each provider a tier, a fallback or the embedder uses gets a check that
// its credentials resolve and a model answers; a provider only kojo.yaml
// mentions is checked too but cannot fail the report.
func TestModelProviders(t *testing.T) {
	ctx := context.Background()
	bedrock, azure, vertex := modelstest.Bedrock(t), modelstest.Azure(t), modelstest.Vertex(t)
	const awsSecret, azureKey = "bedrock-secret-access-key-0123456789", "azure-secret-0123456789abcdef"
	modelstest.AWSCredentials(t, "AKIDKOJOTEST", awsSecret)
	modelstest.GoogleCredentials(t, vertex)
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "")
	t.Setenv("GOOGLE_CLOUD_REGION", "")
	t.Setenv("AZURE_OPENAI_ENDPOINT", "")
	t.Setenv("AZURE_OPENAI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")

	boot := &config.Boot{Server: config.Server{PublicURL: "https://kojo.example.com"}, Models: config.Models{
		Tiers: map[string]config.Tier{
			"fast": {Provider: "bedrock", Model: "us.anthropic.claude-haiku-5-5"},
			"strong": {Provider: "azure", Model: "kojo-strong", Fallbacks: []config.ModelRef{
				{Provider: "vertexai", Model: "gemini-4-carbon"}, {Provider: "openrouter", Model: "anthropic/claude-opus-5.5"}}},
		},
		Budgets: config.Budgets{PerSessionUSD: 5},
		Providers: config.Providers{
			Bedrock:  config.Bedrock{Region: "us-east-1", Endpoint: bedrock.URL},
			Azure:    config.Azure{Endpoint: azure.URL, APIKey: azureKey},
			VertexAI: config.VertexAI{Project: "acme-models", Location: "us-central1", BaseURL: vertex.URL},
			GoogleAI: config.ProviderKey{APIKey: ""},
		},
	}}
	boot.ApplyDefaults()
	st := memory.New()
	cfg := config.NewManager(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, cfg.Load(ctx))
	require.NoError(t, cfg.Seed(ctx, boot, nil))
	gw, err := models.New(ctx, models.Options{Config: boot.Models, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)

	r := doctor.Run(ctx, doctor.Deps{Boot: boot, Store: st, Config: cfg, Models: gw, SkipProbe: true})
	assert.Equal(t, doctor.OK, status(r, "model provider bedrock"))
	assert.Equal(t, "AWS credentials from EnvConfigCredentials, region us-east-1; us.anthropic.claude-haiku-5-5 answers", detail(r, "model provider bedrock"))
	assert.Equal(t, doctor.OK, status(r, "model provider azure"))
	assert.Equal(t, "an API key from kojo.yaml; kojo-strong answers", detail(r, "model provider azure"))
	assert.Equal(t, doctor.OK, status(r, "model provider vertexai"), "a provider used only as a fallback is checked: %s", detail(r, "model provider vertexai"))
	assert.Equal(t, doctor.Fail, status(r, "model provider openrouter"), "a fallback whose provider has no key fails")
	assert.Contains(t, detail(r, "model provider openrouter"), "has no API key configured")
	assert.Equal(t, "(missing)", status(r, "model provider anthropic"), "a provider nothing configures or uses is not listed")
	assert.Equal(t, doctor.OK, status(r, "model tier fast"))
	assert.Equal(t, doctor.OK, status(r, "model tier strong"))

	// A provider kojo.yaml configures and no tier uses: a broken one warns.
	bedrock.Fail(403, `{"message":"The security token included in the request is invalid."}`)
	m := cfg.Snapshot("").Models
	m.Tiers = map[string]config.Tier{"fast": {Provider: "azure", Model: "kojo-fast"}, "strong": {Provider: "azure", Model: "kojo-strong"}}
	_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjModels, m, "test", "")
	require.NoError(t, err)
	r = doctor.Run(ctx, doctor.Deps{Boot: boot, Store: st, Config: cfg, Models: gw, SkipProbe: true})
	assert.Equal(t, doctor.OK, status(r, "model provider bedrock"), "credentials resolve; no model is called")
	assert.Equal(t, "AWS credentials from EnvConfigCredentials, region us-east-1; no tier and no embedder uses it", detail(r, "model provider bedrock"))
	assert.Equal(t, "(missing)", status(r, "model provider openrouter"))

	// The tier itself is down: both the provider and the tier fail.
	azure.Fail(401, `{"error":{"code":"401","message":"Access denied due to invalid subscription key or wrong API endpoint."}}`)
	r = doctor.Run(ctx, doctor.Deps{Boot: boot, Store: st, Config: cfg, Models: gw, SkipProbe: true})
	assert.Equal(t, doctor.Fail, status(r, "model provider azure"))
	assert.Equal(t, doctor.Fail, status(r, "model tier fast"))
	for _, c := range r.Checks {
		assert.NotContains(t, c.Detail, azureKey, c.Name)
		assert.NotContains(t, c.Detail, awsSecret, c.Name)
		assert.NotContains(t, c.Detail, modelstest.VertexToken, c.Name)
	}
}
