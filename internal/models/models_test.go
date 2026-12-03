package models_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/models"
)

const recordings = `
- purpose: orchestrator
  match: "flaky"
  turns:
    - text: "I will reproduce it first."
      tool_calls:
        - name: delegate
          input: { skill: reproduce-bug, task: "reproduce the flaky test" }
    - text: "Done."
- purpose: orchestrator
  turns:
    - text: "generic"
- purpose: "judge:*"
  repeat_last: true
  turns:
    - json: { pass: true, feedback: "looks right" }
`

func settings() config.ModelSettings {
	return config.ModelSettings{Tiers: map[string]config.Tier{
		"fast":   {Provider: "mock", Model: "replay"},
		"strong": {Provider: "mock", Model: "replay", Price: &config.Price{InputPerMTok: 10, OutputPerMTok: 20}},
	}}
}

func newReplay(t *testing.T) models.Gateway {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "scenario.yaml"), []byte(recordings), 0o644))
	gw, err := models.New(context.Background(), models.Options{
		Config: config.Models{Recordings: dir, Tiers: settings().Tiers},
		Getenv: func(string) string { return "" },
	})
	require.NoError(t, err)
	return gw
}

func TestReplayGateway(t *testing.T) {
	gw := newReplay(t)
	ctx := context.Background()
	assert.Equal(t, "replay", gw.Mode())

	tools := []models.ToolDef{{Name: "delegate", Description: "Delegate to a skill.", Schema: map[string]any{
		"type": "object", "properties": map[string]any{"skill": map[string]any{"type": "string"}, "task": map[string]any{"type": "string"}},
	}}}
	req := models.Request{Tier: "strong", Settings: settings(), Purpose: "orchestrator", SessionID: "ses_1",
		System: "You orchestrate. Use {{nothing}} literally.", Tools: tools,
		Messages: []models.Message{models.UserText("the build has a flaky test")}}

	// Turn 1: the more specific recording (with a match) wins and asks for a tool.
	resp, err := gw.Generate(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, "mock/replay", resp.Model)
	assert.Equal(t, "I will reproduce it first.", resp.Message.Text)
	require.Len(t, resp.Message.ToolCalls, 1)
	call := resp.Message.ToolCalls[0]
	assert.Equal(t, "delegate", call.Name)
	assert.NotEmpty(t, call.ID)
	assert.JSONEq(t, `{"skill":"reproduce-bug","task":"reproduce the flaky test"}`, string(call.Input))
	assert.Equal(t, int64(100), resp.TokensIn)
	assert.InDelta(t, (100*10.0+20*20.0)/1e6, resp.CostUSD, 1e-12, "priced with the tier's price")

	// Turn 2: the conversation now holds one model message, so the second turn answers.
	req.Messages = append(req.Messages, resp.Message, models.Message{Role: models.RoleTool, ToolResults: []models.ToolResult{
		{ID: call.ID, Name: call.Name, Output: json.RawMessage(`{"passed":true}`)}}})
	resp, err = gw.Generate(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, "Done.", resp.Message.Text)
	assert.Empty(t, resp.Message.ToolCalls)

	// Turn 3 was never recorded: fail loudly rather than invent an answer.
	req.Messages = append(req.Messages, resp.Message, models.UserText("and now?"))
	_, err = gw.Generate(ctx, req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "turn 3")

	// The unmatched prompt falls to the generic recording.
	resp, err = gw.Generate(ctx, models.Request{Tier: "fast", Settings: settings(), Purpose: "orchestrator",
		Messages: []models.Message{models.UserText("something else")}})
	require.NoError(t, err)
	assert.Equal(t, "generic", resp.Message.Text)
	assert.Zero(t, resp.CostUSD, "a tier without a price costs nothing")

	// Structured answers, wildcard purposes and repeat_last.
	for range 2 {
		resp, err = gw.Generate(ctx, models.Request{Tier: "fast", Settings: settings(), Purpose: "judge:fix-bug",
			Schema:   map[string]any{"type": "object", "properties": map[string]any{"pass": map[string]any{"type": "boolean"}}},
			Messages: []models.Message{models.UserText("grade this")}})
		require.NoError(t, err)
		assert.JSONEq(t, `{"pass":true,"feedback":"looks right"}`, resp.Message.Text)
	}

	_, err = gw.Generate(ctx, models.Request{Tier: "fast", Settings: settings(), Purpose: "risk",
		Messages: []models.Message{models.UserText("x")}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `no recording for purpose "risk"`)

	_, err = gw.Generate(ctx, models.Request{Tier: "huge", Settings: settings(), Purpose: "orchestrator",
		Messages: []models.Message{models.UserText("x")}})
	assert.ErrorContains(t, err, `tier "huge" is not configured`)

	require.NoError(t, gw.Check(ctx, settings(), "fast"))

	vecs, err := gw.Embed(ctx, []string{"run make test before pushing", "make test runs the suite", "kubernetes ingress"})
	require.NoError(t, err)
	require.Len(t, vecs, 3)
	dot := func(a, b []float32) (s float64) {
		for i := range a {
			s += float64(a[i]) * float64(b[i])
		}
		return s
	}
	assert.Greater(t, dot(vecs[0], vecs[1]), dot(vecs[0], vecs[2]), "texts sharing words embed closer")
}

// The googleai provider calls the v1beta Gemini API, which Genkit's plugin is
// written against, whatever version the genai SDK defaults to (v1 since 1.78).
func TestGoogleAIUsesV1beta(t *testing.T) {
	paths := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case paths <- r.URL.Path:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`))
	}))
	t.Cleanup(srv.Close)
	// The genai SDK reads its endpoint override from the environment itself.
	t.Setenv("GOOGLE_GEMINI_BASE_URL", srv.URL)
	t.Setenv("GOOGLE_GENAI_API_VERSION", "")

	tiers := map[string]config.Tier{"fast": {Provider: "googleai", Model: "gemini-4-hydrogen"}}
	gw, err := models.New(context.Background(), models.Options{
		// The loader's default; nothing contacts it.
		Config: config.Models{Tiers: tiers, Providers: config.Providers{Ollama: config.Ollama{URL: "http://localhost:11434"}}},
		Getenv: func(k string) string {
			if k == "GEMINI_API_KEY" {
				return "test-key"
			}
			return ""
		},
	})
	require.NoError(t, err)
	resp, err := gw.Generate(context.Background(), models.Request{Tier: "fast", Settings: config.ModelSettings{Tiers: tiers},
		Purpose: "orchestrator", Messages: []models.Message{models.UserText("hi")}})
	require.NoError(t, err)
	assert.Equal(t, "ok", resp.Message.Text)
	require.NotEmpty(t, paths)
	assert.Equal(t, "/v1beta/models/gemini-4-hydrogen:generateContent", <-paths)
}

func TestCost(t *testing.T) {
	assert.Zero(t, models.Cost(nil, 1000, 1000))
	assert.InDelta(t, 0.035, models.Cost(&config.Price{InputPerMTok: 5, OutputPerMTok: 15}, 1000, 2000), 1e-12)
}
