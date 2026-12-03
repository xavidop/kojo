package config_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// providersDoc is a valid kojo.yaml whose models block is the argument.
func providersDoc(models string) string {
	return `
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
sandbox: { driver: sbx }
models:
` + models
}

func TestCloudProvidersLoad(t *testing.T) {
	b, err := config.Parse([]byte(providersDoc(`
  providers:
    vertexai: { project: acme-models, location: europe-west4 }
    azure: { endpoint: https://acme.openai.azure.com, api_key: "${AZURE_OPENAI_API_KEY}" }
    bedrock: { region: eu-central-1, profile: kojo, endpoint: https://vpce-1.bedrock-runtime.eu-central-1.vpce.amazonaws.com }
  tiers:
    fast: { provider: vertexai, model: gemini-4-hydrogen, fallbacks: [{ provider: azure, model: kojo-fast }] }
    strong: { provider: bedrock, model: us.anthropic.claude-opus-5-5 }
  embedder: { provider: bedrock, model: amazon.titan-embed-text-v2:0 }
`)), lookup(map[string]string{"AZURE_OPENAI_API_KEY": "azure-secret-key-value"}))
	require.NoError(t, err)
	p := b.Models.Providers
	assert.Equal(t, config.VertexAI{Project: "acme-models", Location: "europe-west4"}, p.VertexAI)
	assert.Equal(t, "https://acme.openai.azure.com", p.Azure.Endpoint)
	assert.Equal(t, "eu-central-1", p.Bedrock.Region)
	assert.Equal(t, "kojo", p.Bedrock.Profile)

	red := b.Redacted()
	assert.NotContains(t, red.Models.Providers.Azure.APIKey, "azure-secret-key-value", "the Azure key is masked")
	assert.NotEmpty(t, red.Models.Providers.Azure.APIKey)

	// Settings left out may come from the environment at start: not an error.
	_, err = config.Parse([]byte(providersDoc(`
  tiers:
    fast: { provider: azure, model: kojo-fast }
    strong: { provider: bedrock, model: us.anthropic.claude-opus-5-5 }
`)), lookup(nil))
	require.NoError(t, err)

	// http is accepted on a loopback host: a local proxy or a test server.
	_, err = config.Parse([]byte(providersDoc(`
  providers:
    azure: { endpoint: "http://127.0.0.1:8080" }
    bedrock: { endpoint: "http://localhost:4566" }
  tiers:
    fast: { provider: azure, model: a }
    strong: { provider: azure, model: b }
`)), lookup(nil))
	require.NoError(t, err)
}

func TestCloudProvidersReject(t *testing.T) {
	tiers := `
  tiers:
    fast: { provider: anthropic, model: a }
    strong: { provider: anthropic, model: b }
`
	cases := map[string]struct{ providers, want string }{
		"vertex bad project":   {`vertexai: { project: "My Project" }`, `vertexai.project "My Project" is not a Google Cloud project ID`},
		"vertex bad location":  {`vertexai: { location: "us central" }`, `vertexai.location "us central" is not a Google Cloud location`},
		"vertex bad base url":  {`vertexai: { base_url: "proxy.internal" }`, `vertexai.base_url: "proxy.internal" is not an absolute http(s) URL`},
		"azure http endpoint":  {`azure: { endpoint: "http://acme.openai.azure.com" }`, `azure.endpoint: "http://acme.openai.azure.com" must use https`},
		"azure query":          {`azure: { endpoint: "https://acme.openai.azure.com/?api-version=1" }`, `azure.endpoint: "https://acme.openai.azure.com/?api-version=1" has a query or a fragment`},
		"bedrock bad region":   {`bedrock: { region: "US East" }`, `bedrock.region "US East" is not an AWS region such as us-east-1`},
		"bedrock http":         {`bedrock: { endpoint: "http://bedrock.example.com" }`, `bedrock.endpoint: "http://bedrock.example.com" must use https`},
		"bedrock has no keys":  {`bedrock: { access_key_id: "AKIA" }`, `field access_key_id not found`},
		"azure has no version": {`azure: { api_version: "2025-03-01-preview" }`, `field api_version not found`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse([]byte(providersDoc("  providers:\n    "+c.providers+"\n"+tiers)), lookup(nil))
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
		})
	}

	_, err := config.Parse([]byte(providersDoc(`
  tiers:
    fast: { provider: azure-openai, model: a }
    strong: { provider: anthropic, model: b }
`)), lookup(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown provider "azure-openai" (one of anthropic, openai, googleai, vertexai, azure, bedrock, openrouter, ollama, mock`)
}
