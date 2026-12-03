package mattermost_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/app"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
)

// TestWiredIntoTheApp builds kōjō from a kojo.yaml with a chat.mattermost
// block and checks the three places the adapter has to show up: the chat
// surfaces of the engine, the public routes, and kojo doctor.
func TestWiredIntoTheApp(t *testing.T) {
	const token = "bot-token-for-the-wiring-test"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v4/users/me" || r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, `{"id":"api.context.session_expired.app_error","message":"Invalid or expired session, please login again.","status_code":401}`, http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"id":"botbotbotbotbotbotbotbot01","username":"kojo","is_bot":true}`)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "r.yaml"), []byte("- purpose: orchestrator\n  turns:\n    - text: ok\n"), 0o644))
	build := func(botToken string) *app.App {
		boot := &config.Boot{
			Server: config.Server{PublicURL: "https://kojo.test", Auth: config.Auth{Tokens: []config.APIToken{{Name: "ci", Token: "api-token-0123456789abcdef", Role: config.RoleOperator}}}},
			Models: config.Models{Recordings: dir, Tiers: map[string]config.Tier{
				"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"},
			}},
			Sandbox: config.Sandbox{Driver: config.DriverFake},
			Chat:    config.Chat{Mattermost: &config.Mattermost{URL: server.URL, Token: botToken, ActionSecret: "0123456789abcdef0123456789abcdef"}},
		}
		boot.ApplyDefaults()
		a, err := app.Build(context.Background(), boot, app.Options{
			Logger: slog.New(slog.DiscardHandler), MemoryStore: true,
		})
		require.NoError(t, err)
		t.Cleanup(a.Close)
		return a
	}
	chatCheck := func(a *app.App) doctor.Check {
		for _, c := range a.Doctor(context.Background(), true).Checks {
			if c.Name == "chat mattermost" {
				return c
			}
		}
		t.Fatal("kojo doctor has no \"chat mattermost\" check")
		return doctor.Check{}
	}

	a := build(token)
	require.Contains(t, a.Chats, "mattermost", "the adapter is one of the engine's chat surfaces")
	assert.Equal(t, "mattermost", a.Chats["mattermost"].Name())
	assert.Equal(t, doctor.OK, chatCheck(a).Status, "kojo doctor checks the token")

	// The route the Mattermost server calls is on the public server, and it
	// refuses a click that is not signed.
	h, err := a.Handler(context.Background())
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mattermost/actions", strings.NewReader(`{"user_id":"u","post_id":"p","context":{"approval":"a","value":"approve"}}`)))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	refused := chatCheck(build("another-token"))
	assert.Equal(t, doctor.Fail, refused.Status)
	assert.Contains(t, refused.Detail, "does not accept the token")
}
