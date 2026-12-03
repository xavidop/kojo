package models_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/models/modelstest"
)

// cloudGateway builds the embedded gateway. env is everything kōjō's own
// lookups see; the provider SDKs read the process environment themselves.
func cloudGateway(t *testing.T, cfg config.Models, env map[string]string, logs *bytes.Buffer) models.Gateway {
	t.Helper()
	if cfg.Providers.Ollama.URL == "" {
		cfg.Providers.Ollama.URL = "http://localhost:11434" // the loader's default; nothing contacts it
	}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	gw, err := models.New(context.Background(), models.Options{Config: cfg, Logger: log,
		Getenv: func(k string) string { return env[k] }})
	require.NoError(t, err)
	return gw
}

var readFile = []models.ToolDef{{Name: "read_file", Description: "Read a file of the workspace.", Schema: map[string]any{
	"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []any{"path"},
}}}

// toolTurn asks for a tool call, answers it, and asks again: the second
// request must carry the call and its result with the provider's own ID.
func toolTurn(t *testing.T, gw models.Gateway, tiers map[string]config.Tier, tier string) (first, second *models.Response) {
	t.Helper()
	ctx := context.Background()
	req := models.Request{Tier: tier, Settings: config.ModelSettings{Tiers: tiers}, Purpose: "subagent:fix-bug",
		System: "You fix bugs.", Tools: readFile, Messages: []models.Message{models.UserText("fix the bug")}}
	first, err := gw.Generate(ctx, req)
	require.NoError(t, err)
	require.Len(t, first.Message.ToolCalls, 1)
	call := first.Message.ToolCalls[0]
	assert.Equal(t, "read_file", call.Name)
	assert.JSONEq(t, `{"path":"main.go"}`, string(call.Input))

	req.Messages = append(req.Messages, first.Message, models.Message{Role: models.RoleTool, ToolResults: []models.ToolResult{
		{ID: call.ID, Name: call.Name, Output: json.RawMessage(`{"content":"package main"}`)}}})
	second, err = gw.Generate(ctx, req)
	require.NoError(t, err)
	return first, second
}

func assertNoSecret(t *testing.T, secret string, texts ...string) {
	t.Helper()
	for _, s := range texts {
		assert.NotContains(t, s, secret)
	}
}

func TestAzure(t *testing.T) {
	ctx := context.Background()
	srv := modelstest.Azure(t)
	const key = "azure-secret-0123456789abcdef"
	tiers := map[string]config.Tier{
		"fast":   {Provider: "azure", Model: "kojo-fast", Price: &config.Price{InputPerMTok: 1, OutputPerMTok: 2}},
		"strong": {Provider: "azure", Model: "kojo-strong", Fallbacks: []config.ModelRef{{Provider: "azure", Model: "kojo-fast"}}},
	}
	var logs bytes.Buffer
	gw := cloudGateway(t, config.Models{Tiers: tiers, Embedder: &config.ModelRef{Provider: "azure", Model: "kojo-embed"},
		Providers: config.Providers{Azure: config.Azure{Endpoint: srv.URL, APIKey: key}}}, nil, &logs)

	first, second := toolTurn(t, gw, tiers, "fast")
	assert.Equal(t, "azure/kojo-fast", first.Model, "kōjō's provider name and the deployment")
	assert.Equal(t, "call_azure_1", first.Message.ToolCalls[0].ID, "the provider's call ID")
	assert.Equal(t, int64(11), first.TokensIn)
	assert.Equal(t, int64(3), first.TokensOut)
	assert.InDelta(t, (11*1.0+3*2.0)/1e6, first.CostUSD, 1e-12, "priced with the tier's price")
	assert.NotEmpty(t, second.Message.ToolCalls)

	req, ok := srv.Last("/chat/completions")
	require.True(t, ok)
	assert.Equal(t, "POST", req.Method)
	assert.Equal(t, "/openai/v1/chat/completions", req.Path, "the v1 API under the endpoint")
	assert.Equal(t, key, req.Header.Get("Api-Key"), "a key goes in Azure's api-key header")
	assert.Empty(t, req.Header.Get("Authorization"), "and not as a bearer token")
	assert.Equal(t, "kojo-fast", req.Body["model"], "the deployment name is the request's model")
	assert.Empty(t, req.Header.Get("OpenAI-Organization"))
	msgs, _ := req.Body["messages"].([]any)
	require.Len(t, msgs, 4, "system, user, the tool call and its result")
	assert.Equal(t, "call_azure_1", msgs[3].(map[string]any)["tool_call_id"])

	// Team memory's embedder.
	vecs, err := gw.Embed(ctx, []string{"run make test", "kubernetes ingress"})
	require.NoError(t, err)
	require.Len(t, vecs, 2)
	assert.Equal(t, []float32{0.1, 0.2, 1}, vecs[1])
	emb, ok := srv.Last("/embeddings")
	require.True(t, ok)
	assert.Equal(t, "/openai/v1/embeddings", emb.Path)
	assert.Equal(t, "kojo-embed", emb.Body["model"])
	assert.Equal(t, key, emb.Header.Get("Api-Key"))

	// What doctor reports: where the key came from, and a model that answers.
	checks := gw.CheckProviders(ctx, config.ModelSettings{Tiers: tiers})
	require.Len(t, checks, 1)
	assert.Equal(t, "azure", checks[0].Provider)
	require.NoError(t, checks[0].Err)
	assert.Equal(t, "an API key from kojo.yaml; kojo-fast answers", checks[0].Detail)

	// A refused call: the error and the fallback's warning name the
	// deployment, never the key.
	srv.Fail(401, `{"error":{"code":"401","message":"Access denied due to invalid subscription key or wrong API endpoint."}}`)
	_, err = gw.Generate(ctx, models.Request{Tier: "strong", Settings: config.ModelSettings{Tiers: tiers}, Purpose: "orchestrator",
		Messages: []models.Message{models.UserText("hi")}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "azure/kojo-strong")
	assert.Contains(t, logs.String(), "trying the tier's fallback")
	checks = gw.CheckProviders(ctx, config.ModelSettings{Tiers: tiers})
	require.Error(t, checks[0].Err)
	assertNoSecret(t, key, err.Error(), logs.String(), checks[0].Err.Error())
}

func TestAzureEndpointAndEnvironment(t *testing.T) {
	srv := modelstest.Azure(t)
	tiers := map[string]config.Tier{"fast": {Provider: "azure", Model: "kojo-fast"}, "strong": {Provider: "azure", Model: "kojo-strong"}}
	// From the environment, with an endpoint that already names the v1 API.
	gw := cloudGateway(t, config.Models{Tiers: tiers}, map[string]string{
		"AZURE_OPENAI_ENDPOINT": srv.URL + "/openai/v1/", "AZURE_OPENAI_API_KEY": "env-key-0123456789"}, &bytes.Buffer{})
	resp, err := gw.Generate(context.Background(), models.Request{Tier: "strong", Settings: config.ModelSettings{Tiers: tiers},
		Purpose: "orchestrator", Messages: []models.Message{models.UserText("hi")}})
	require.NoError(t, err)
	assert.Equal(t, "OK", resp.Message.Text)
	req, _ := srv.Last("/chat/completions")
	assert.Equal(t, "/openai/v1/chat/completions", req.Path, "not /openai/v1/openai/v1")
	assert.Equal(t, "env-key-0123456789", req.Header.Get("Api-Key"))
	checks := gw.CheckProviders(context.Background(), config.ModelSettings{Tiers: tiers})
	require.Len(t, checks, 1)
	assert.Equal(t, "an API key from AZURE_OPENAI_API_KEY; kojo-fast answers", checks[0].Detail)

	// A key is not sent over plain http, wherever the endpoint came from.
	gw = cloudGateway(t, config.Models{Tiers: tiers}, map[string]string{
		"AZURE_OPENAI_ENDPOINT": "http://acme.openai.azure.com", "AZURE_OPENAI_API_KEY": "env-key-0123456789"}, &bytes.Buffer{})
	_, err = gw.Generate(context.Background(), models.Request{Tier: "fast", Settings: config.ModelSettings{Tiers: tiers},
		Messages: []models.Message{models.UserText("hi")}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider azure has an unusable endpoint")
	assert.Contains(t, err.Error(), "must use https")
}

func TestBedrock(t *testing.T) {
	ctx := context.Background()
	srv := modelstest.Bedrock(t)
	const keyID, secret = "AKIDKOJOTEST", "bedrock-secret-access-key-0123456789"
	modelstest.AWSCredentials(t, keyID, secret)
	const model = "us.anthropic.claude-haiku-5-5"
	tiers := map[string]config.Tier{
		"fast":   {Provider: "bedrock", Model: model, Price: &config.Price{InputPerMTok: 0.10, OutputPerMTok: 0.50}},
		"strong": {Provider: "bedrock", Model: "us.anthropic.claude-opus-5-5", Fallbacks: []config.ModelRef{{Provider: "bedrock", Model: model}}},
	}
	var logs bytes.Buffer
	gw := cloudGateway(t, config.Models{Tiers: tiers, Embedder: &config.ModelRef{Provider: "bedrock", Model: "amazon.titan-embed-text-v2:0"},
		Providers: config.Providers{Bedrock: config.Bedrock{Region: "us-east-1", Endpoint: srv.URL}}}, nil, &logs)

	first, second := toolTurn(t, gw, tiers, "fast")
	assert.Equal(t, "bedrock/"+model, first.Model)
	assert.Equal(t, "tooluse_bedrock_1", first.Message.ToolCalls[0].ID)
	assert.Equal(t, int64(12), first.TokensIn)
	assert.Equal(t, int64(7), first.TokensOut)
	assert.InDelta(t, (12*0.10+7*0.50)/1e6, first.CostUSD, 1e-12)
	assert.NotEmpty(t, second.Message.ToolCalls)

	req, ok := srv.Last("/converse")
	require.True(t, ok)
	assert.Equal(t, "POST", req.Method)
	assert.Equal(t, "/model/"+model+"/converse", req.Path, "the Converse API of the model")
	auth := req.Header.Get("Authorization")
	assert.True(t, strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential="+keyID+"/"), "signed with SigV4: %s", auth)
	assert.Contains(t, auth, "/us-east-1/bedrock/aws4_request")
	assert.Contains(t, auth, "SignedHeaders=")
	assert.Contains(t, auth, "Signature=")
	assert.NotEmpty(t, req.Header.Get("X-Amz-Date"))
	system, _ := req.Body["system"].([]any)
	require.Len(t, system, 1)
	assert.Equal(t, "You fix bugs.", system[0].(map[string]any)["text"])
	msgs, _ := req.Body["messages"].([]any)
	require.Len(t, msgs, 3, "user, the tool call and its result")
	result := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)["toolResult"].(map[string]any)
	assert.Equal(t, "tooluse_bedrock_1", result["toolUseId"])

	// Team memory's embedder, registered with the plugin at first use.
	vecs, err := gw.Embed(ctx, []string{"run make test"})
	require.NoError(t, err)
	assert.Equal(t, [][]float32{{0.3, 0.2, 0.1}}, vecs)
	emb, ok := srv.Last("/invoke")
	require.True(t, ok)
	assert.Equal(t, "/model/amazon.titan-embed-text-v2:0/invoke", emb.Path)
	assert.Equal(t, "/model/amazon.titan-embed-text-v2%3A0/invoke", emb.RawPath, "the model ID is escaped in the path")
	assert.Equal(t, "run make test", emb.Body["inputText"])

	checks := gw.CheckProviders(ctx, config.ModelSettings{Tiers: tiers})
	require.Len(t, checks, 1)
	require.NoError(t, checks[0].Err)
	assert.Equal(t, "AWS credentials from EnvConfigCredentials, region us-east-1; "+model+" answers", checks[0].Detail)

	srv.Fail(403, `{"message":"The security token included in the request is invalid."}`)
	_, err = gw.Generate(ctx, models.Request{Tier: "strong", Settings: config.ModelSettings{Tiers: tiers}, Purpose: "orchestrator",
		Messages: []models.Message{models.UserText("hi")}})
	require.Error(t, err)
	assert.Contains(t, logs.String(), "trying the tier's fallback")
	checks = gw.CheckProviders(ctx, config.ModelSettings{Tiers: tiers})
	require.Error(t, checks[0].Err)
	assertNoSecret(t, secret, err.Error(), logs.String(), checks[0].Err.Error())
}

func TestBedrockAPIKey(t *testing.T) {
	srv, ca := modelstest.BedrockTLS(t)
	modelstest.AWSCredentials(t, "", "")
	t.Setenv("AWS_CA_BUNDLE", ca)
	// A Bedrock API key and an endpoint from the variables the SDK reads
	// itself; the region from AWS_REGION.
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "bedrock-api-key-0123456789")
	t.Setenv("AWS_ENDPOINT_URL_BEDROCK_RUNTIME", srv.URL)
	tiers := map[string]config.Tier{"fast": {Provider: "bedrock", Model: "eu.anthropic.claude-haiku-5-5"}, "strong": {Provider: "bedrock", Model: "eu.anthropic.claude-opus-5-5"}}
	gw := cloudGateway(t, config.Models{Tiers: tiers}, map[string]string{"AWS_REGION": "eu-west-1"}, &bytes.Buffer{})
	checks := gw.CheckProviders(context.Background(), config.ModelSettings{Tiers: tiers})
	require.Len(t, checks, 1)
	require.NoError(t, checks[0].Err)
	assert.Equal(t, "a Bedrock API key from AWS_BEARER_TOKEN_BEDROCK, region eu-west-1; eu.anthropic.claude-haiku-5-5 answers", checks[0].Detail)
	req, ok := srv.Last("/converse")
	require.True(t, ok)
	assert.Equal(t, "Bearer bedrock-api-key-0123456789", req.Header.Get("Authorization"))
}

func TestVertexAI(t *testing.T) {
	ctx := context.Background()
	srv := modelstest.Vertex(t)
	modelstest.GoogleCredentials(t, srv)
	// The API version is pinned: the SDK's variable cannot move it.
	t.Setenv("GOOGLE_GENAI_API_VERSION", "v1")
	tiers := map[string]config.Tier{
		"fast":   {Provider: "vertexai", Model: "gemini-4-hydrogen", Price: &config.Price{InputPerMTok: 0.3, OutputPerMTok: 2.5}},
		"strong": {Provider: "vertexai", Model: "gemini-4-carbon", Fallbacks: []config.ModelRef{{Provider: "vertexai", Model: "gemini-4-hydrogen"}}},
	}
	var logs bytes.Buffer
	gw := cloudGateway(t, config.Models{Tiers: tiers, Embedder: &config.ModelRef{Provider: "vertexai", Model: "gemini-embedding-2"},
		Providers: config.Providers{VertexAI: config.VertexAI{Project: "acme-models", Location: "europe-west4", BaseURL: srv.URL}}}, nil, &logs)

	first, _ := toolTurn(t, gw, tiers, "fast")
	assert.Equal(t, "vertexai/gemini-4-hydrogen", first.Model)
	assert.Equal(t, int64(9), first.TokensIn)
	assert.Equal(t, int64(2), first.TokensOut)
	assert.InDelta(t, (9*0.3+2*2.5)/1e6, first.CostUSD, 1e-12)

	path := modelstest.VertexPath("acme-models", "europe-west4", "gemini-4-hydrogen", "generateContent")
	req, ok := srv.Last(":generateContent")
	require.True(t, ok)
	assert.Equal(t, path, req.Path, "projects/{p}/locations/{l}/publishers/google/models/{m} under v1beta1")
	assert.Equal(t, "Bearer "+modelstest.VertexToken, req.Header.Get("Authorization"), "a token from Application Default Credentials")
	tok, ok := srv.Last("/token")
	require.True(t, ok, "the token came from the key file's token endpoint")
	assert.Contains(t, tok.Body["form"], "grant_type=urn")

	// Genkit sends a Gemini embedding model on Vertex AI one text per call.
	vecs, err := gw.Embed(ctx, []string{"run make test", "kubernetes ingress"})
	require.NoError(t, err)
	require.Len(t, vecs, 2)
	assert.Equal(t, []float32{0.5, 0.5, 0}, vecs[1])
	embedPath := modelstest.VertexPath("acme-models", "europe-west4", "gemini-embedding-2", "embedContent")
	calls := 0
	for _, r := range srv.Requests() {
		if r.Path == embedPath {
			calls++
		}
	}
	assert.Equal(t, 2, calls)

	checks := gw.CheckProviders(ctx, config.ModelSettings{Tiers: tiers})
	require.Len(t, checks, 1)
	require.NoError(t, checks[0].Err)
	assert.Equal(t, "Google Cloud credentials give a token for project acme-models, location europe-west4; gemini-4-hydrogen answers", checks[0].Detail)

	srv.Fail(403, `{"error":{"code":403,"message":"Permission denied on resource project acme-models.","status":"PERMISSION_DENIED"}}`)
	_, err = gw.Generate(ctx, models.Request{Tier: "strong", Settings: config.ModelSettings{Tiers: tiers}, Purpose: "orchestrator",
		Messages: []models.Message{models.UserText("hi")}})
	require.Error(t, err)
	assert.Contains(t, logs.String(), "trying the tier's fallback")
	key, err2 := os.ReadFile(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"))
	require.NoError(t, err2)
	var sa map[string]string
	require.NoError(t, json.Unmarshal(key, &sa))
	assertNoSecret(t, modelstest.VertexToken, err.Error(), logs.String())
	assertNoSecret(t, strings.Split(sa["private_key"], "\n")[1], err.Error(), logs.String())
}

// A provider that is not configured is no start error: its models fail
// with the reason, and doctor reports it.
func TestCloudProvidersNotConfigured(t *testing.T) {
	ctx := context.Background()
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "absent.json"))
	tiers := map[string]config.Tier{
		"fast":   {Provider: "bedrock", Model: "us.anthropic.claude-haiku-5-5"},
		"strong": {Provider: "vertexai", Model: "gemini-4-carbon", Fallbacks: []config.ModelRef{{Provider: "azure", Model: "kojo-strong"}, {Provider: "skynet", Model: "t-800"}}},
	}
	gw := cloudGateway(t, config.Models{Tiers: tiers}, nil, &bytes.Buffer{})
	settings := config.ModelSettings{Tiers: tiers}

	_, err := gw.Generate(ctx, models.Request{Tier: "fast", Settings: settings, Messages: []models.Message{models.UserText("hi")}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider bedrock has no region configured (models.providers.bedrock.region, AWS_REGION or AWS_DEFAULT_REGION) (model us.anthropic.claude-haiku-5-5)")
	_, err = gw.Generate(ctx, models.Request{Tier: "strong", Settings: settings, Messages: []models.Message{models.UserText("hi")}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider vertexai has no project configured (models.providers.vertexai.project or GOOGLE_CLOUD_PROJECT)")
	assert.Contains(t, err.Error(), "provider azure has no endpoint configured (models.providers.azure.endpoint or AZURE_OPENAI_ENDPOINT)")
	assert.Contains(t, err.Error(), "provider skynet is not a provider of the embedded gateway")

	byName := map[string]models.ProviderCheck{}
	for _, c := range gw.CheckProviders(ctx, settings) {
		byName[c.Provider] = c
	}
	require.Len(t, byName, 4)
	for _, name := range []string{"bedrock", "vertexai", "azure", "skynet"} {
		assert.True(t, byName[name].Used, name)
		assert.Error(t, byName[name].Err, name)
	}

	// Project and location set, but no credentials anywhere: reported, not fatal.
	gw = cloudGateway(t, config.Models{Tiers: tiers, Providers: config.Providers{VertexAI: config.VertexAI{Project: "acme-models", Location: "us-central1"}}},
		nil, &bytes.Buffer{})
	_, err = gw.Generate(ctx, models.Request{Tier: "strong", Settings: settings, Messages: []models.Message{models.UserText("hi")}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider vertexai found no Google Cloud credentials")
}

// KOJO_LIVE_MODELS switches a recordings setup to the cloud provider, and
// KOJO_RECORD writes what it answers.
func TestCloudProviderLiveAndRecord(t *testing.T) {
	srv := modelstest.Bedrock(t)
	modelstest.AWSCredentials(t, "AKIDKOJOTEST", "bedrock-secret-access-key-0123456789")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "scenario.yaml"), []byte(recordings), 0o644))
	tiers := map[string]config.Tier{"fast": {Provider: "bedrock", Model: "us.anthropic.claude-haiku-5-5"}, "strong": {Provider: "bedrock", Model: "us.anthropic.claude-opus-5-5"}}
	cfg := config.Models{Tiers: tiers, Recordings: dir, Providers: config.Providers{Bedrock: config.Bedrock{Region: "us-east-1", Endpoint: srv.URL}}}
	req := models.Request{Tier: "fast", Settings: config.ModelSettings{Tiers: tiers}, Purpose: "orchestrator", SessionID: "ses_live",
		Messages: []models.Message{models.UserText("something")}}

	replay := cloudGateway(t, cfg, nil, &bytes.Buffer{})
	assert.Equal(t, "replay", replay.Mode())
	resp, err := replay.Generate(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "generic", resp.Message.Text)
	assert.Empty(t, srv.Requests(), "replay calls no provider")

	live := cloudGateway(t, cfg, map[string]string{"KOJO_LIVE_MODELS": "1", "KOJO_RECORD": "1"}, &bytes.Buffer{})
	assert.Equal(t, "embedded", live.Mode())
	resp, err = live.Generate(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "OK", resp.Message.Text)
	assert.Equal(t, "bedrock/us.anthropic.claude-haiku-5-5", resp.Model)
	recorded, err := os.ReadFile(filepath.Join(dir, "recorded", "ses_live_orchestrator.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(recorded), "text: OK")
}

// Generate sends the system text as written: braces in a skill's
// instructions reach the model unchanged, with no escaping added.
func TestSystemTextReachesTheModelAsWritten(t *testing.T) {
	srv := modelstest.Azure(t)
	tiers := map[string]config.Tier{"fast": {Provider: "azure", Model: "kojo-fast"}}
	gw := cloudGateway(t, config.Models{Tiers: tiers,
		Providers: config.Providers{Azure: config.Azure{Endpoint: srv.URL, APIKey: "azure-secret-0123456789abcdef"}}}, nil, &bytes.Buffer{})
	const system = "Name the file {{.Name}} and keep {{ literal }} braces."
	_, err := gw.Generate(context.Background(), models.Request{Tier: "fast", Settings: config.ModelSettings{Tiers: tiers},
		Purpose: "subagent:fix-bug", System: system, Tools: readFile, Messages: []models.Message{models.UserText("go")}})
	require.NoError(t, err)
	req, ok := srv.Last("/chat/completions")
	require.True(t, ok)
	msgs, _ := req.Body["messages"].([]any)
	require.NotEmpty(t, msgs)
	assert.Equal(t, system, msgs[0].(map[string]any)["content"])
}
