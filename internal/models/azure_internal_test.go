package models

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/models/modelstest"
)

// entraCredential is a Microsoft Entra ID credential that counts the tokens
// it gives.
type entraCredential struct {
	mu     sync.Mutex
	calls  int
	scopes []string
	ttl    time.Duration
	err    error
}

func (c *entraCredential) GetToken(_ context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return azcore.AccessToken{}, c.err
	}
	c.calls++
	c.scopes = opts.Scopes
	return azcore.AccessToken{Token: "entra-token", ExpiresOn: time.Now().Add(c.ttl)}, nil
}

func TestAzureEntraID(t *testing.T) {
	ctx := context.Background()
	srv := modelstest.Azure(t)
	tiers := map[string]config.Tier{"fast": {Provider: "azure", Model: "kojo-fast"}, "strong": {Provider: "azure", Model: "kojo-strong"}}
	settings := config.ModelSettings{Tiers: tiers}
	cred := &entraCredential{ttl: time.Hour}
	gw, err := New(ctx, Options{
		Config: config.Models{Tiers: tiers, Providers: config.Providers{
			Azure:  config.Azure{Endpoint: srv.URL}, // no key: Entra ID
			Ollama: config.Ollama{URL: "http://localhost:11434"}}},
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		Getenv:          func(string) string { return "" },
		azureCredential: cred,
	})
	require.NoError(t, err)

	for range 2 {
		resp, err := gw.Generate(ctx, Request{Tier: "fast", Settings: settings, Purpose: "orchestrator", Messages: []Message{UserText("hi")}})
		require.NoError(t, err)
		assert.Equal(t, "OK", resp.Message.Text)
	}
	req, ok := srv.Last("/chat/completions")
	require.True(t, ok)
	assert.Equal(t, "/openai/v1/chat/completions", req.Path)
	assert.Equal(t, "Bearer entra-token", req.Header.Get("Authorization"))
	assert.Empty(t, req.Header.Get("Api-Key"))
	assert.Equal(t, 1, cred.calls, "a token is reused until shortly before it expires")
	assert.Equal(t, []string{"https://ai.azure.com/.default"}, cred.scopes)

	checks := gw.CheckProviders(ctx, settings)
	require.Len(t, checks, 1)
	require.NoError(t, checks[0].Err)
	assert.Equal(t, "Microsoft Entra ID gives a token for https://ai.azure.com/.default; kojo-fast answers", checks[0].Detail)

	// A token about to expire is replaced.
	cred.ttl = time.Minute
	tokens := &entraTokens{cred: cred}
	for range 2 {
		_, err := tokens.get(ctx)
		require.NoError(t, err)
	}
	assert.Equal(t, 3, cred.calls, "both calls fetched a token")

	// No token: the call fails, and doctor says the credentials do not resolve.
	cred.err = errors.New("DefaultAzureCredential: failed to acquire a token")
	gw, err = New(ctx, Options{
		Config: config.Models{Tiers: tiers, Providers: config.Providers{Azure: config.Azure{Endpoint: srv.URL}, Ollama: config.Ollama{URL: "http://localhost:11434"}}},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Getenv: func(string) string { return "" }, azureCredential: cred,
	})
	require.NoError(t, err)
	_, err = gw.Generate(ctx, Request{Tier: "fast", Settings: settings, Purpose: "orchestrator", Messages: []Message{UserText("hi")}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Microsoft Entra ID")
	checks = gw.CheckProviders(ctx, settings)
	require.Len(t, checks, 1)
	require.Error(t, checks[0].Err)
	assert.Contains(t, checks[0].Err.Error(), "credentials do not resolve: DefaultAzureCredential: failed to acquire a token")
}
