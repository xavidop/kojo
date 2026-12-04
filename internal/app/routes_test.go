package app_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/app"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/alerts"
	"github.com/xavidop/kojo/internal/surfaces/asana"
	"github.com/xavidop/kojo/internal/surfaces/bitbucket"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/datadog"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forgejo"
	"github.com/xavidop/kojo/internal/surfaces/github"
	"github.com/xavidop/kojo/internal/surfaces/gitlab"
	"github.com/xavidop/kojo/internal/surfaces/jira"
	"github.com/xavidop/kojo/internal/surfaces/linear"
	"github.com/xavidop/kojo/internal/surfaces/mattermost"
	"github.com/xavidop/kojo/internal/surfaces/sentry"
	"github.com/xavidop/kojo/internal/surfaces/slack"
	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// everySurface gives the app the real adapter of every surface that takes
// requests over HTTP (Teams' JWT check is covered in its own package: it
// fetches Microsoft's keys), and returns each of their routes with headers
// that sign a delivery wrongly.
func everySurface(t *testing.T, a *app.App) map[string]http.Header {
	t.Helper()
	const secret = "a-webhook-secret-0123456789"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))

	gh, err := github.New(config.GitHub{AppID: "1", PrivateKey: keyPEM, WebhookSecret: secret})
	require.NoError(t, err)
	gl, err := gitlab.New(config.GitLab{Token: "t", WebhookSecret: secret})
	require.NoError(t, err)
	fj, err := forgejo.New(config.Forgejo{BaseURL: "https://forgejo.test", Token: "t", WebhookSecret: secret})
	require.NoError(t, err)
	bb, err := bitbucket.New(config.Bitbucket{Workspace: "acme", Token: "t", WebhookSecret: secret})
	require.NoError(t, err)
	a.Forges = map[string]forge.Forge{gh.Name(): gh, gl.Name(): gl, fj.Name(): fj, bb.Name(): bb}

	lin, err := linear.New(config.Linear{APIKey: "k", WebhookSecret: secret})
	require.NoError(t, err)
	ji, err := jira.New(config.Jira{BaseURL: "https://acme.atlassian.test", Email: "kojo@acme.test", APIToken: "t", WebhookSecret: secret})
	require.NoError(t, err)
	as, err := asana.New(config.Asana{Token: "t", WebhookSecrets: []string{secret}})
	require.NoError(t, err)
	a.Trackers = map[string]tracker.Tracker{lin.Name(): lin, ji.Name(): ji, as.Name(): as}

	se, err := sentry.New(config.Sentry{Org: "acme", ClientSecret: secret, Token: "t"})
	require.NoError(t, err)
	dd, err := datadog.New(config.Datadog{APIKey: "k", AppKey: "k", WebhookSecret: secret + "-0123456789"})
	require.NoError(t, err)
	a.Alerts = map[string]alerts.Source{se.Name(): se, dd.Name(): dd}

	sl, err := slack.New(config.Slack{Mode: slack.ModeHTTP, BotToken: "xoxb-t", SigningSecret: secret})
	require.NoError(t, err)
	mm, err := mattermost.New(config.Mattermost{URL: "https://chat.acme.test", Token: "t", ActionSecret: secret}, a.Boot.Server.PublicURL)
	require.NoError(t, err)
	a.Chats = map[string]chat.Adapter{sl.Name(): sl, mm.Name(): mm}

	now := fmt.Sprint(time.Now().Unix())
	return map[string]http.Header{
		"/webhooks/github":     {"X-Hub-Signature-256": {"sha256=00"}, "X-Github-Event": {"issue_comment"}},
		"/webhooks/gitlab":     {"X-Gitlab-Token": {"not-the-secret"}, "X-Gitlab-Event": {"Note Hook"}},
		"/webhooks/forgejo":    {"X-Forgejo-Signature": {"00"}, "X-Forgejo-Event": {"issue_comment"}},
		"/webhooks/bitbucket":  {"X-Hub-Signature": {"sha256=00"}, "X-Event-Key": {"pullrequest:comment_created"}},
		"/webhooks/linear":     {"Linear-Signature": {"00"}},
		"/webhooks/jira":       {"X-Hub-Signature": {"sha256=00"}},
		"/webhooks/asana":      {"X-Hook-Signature": {"00"}},
		"/webhooks/sentry":     {"Sentry-Hook-Signature": {"00"}, "Sentry-Hook-Resource": {"event_alert"}},
		"/webhooks/datadog":    {datadog.HeaderSecret: {secret}},
		slack.EventsPath:       {"X-Slack-Signature": {"v0=00"}, "X-Slack-Request-Timestamp": {now}},
		slack.InteractivePath:  {"X-Slack-Signature": {"v0=00"}, "X-Slack-Request-Timestamp": {now}},
		mattermost.ActionsPath: {},
	}
}

// TestUnsignedRequestsAreRefused sends every route of everySurface a
// delivery with no signature and one with a wrong one (Datadog signs
// nothing: its webhook carries a secret header, sent missing and with a
// near miss). Each is refused before anything is read, and nothing is
// queued.
func TestUnsignedRequestsAreRefused(t *testing.T) {
	ctx := context.Background()
	a, _, _ := newApp(t)
	routes := everySurface(t, a)

	h, err := a.Handler(ctx)
	require.NoError(t, err)
	post := func(path string, header http.Header) int {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"action":"triggered","type":"event_callback","events":[{}]}`))
		r.Header.Set("Content-Type", "application/json")
		for k, v := range header {
			r.Header[k] = v
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	for path, wrong := range routes {
		assert.Equal(t, http.StatusUnauthorized, post(path, nil), "%s without a signature", path)
		assert.Equal(t, http.StatusUnauthorized, post(path, wrong), "%s with a wrong signature", path)
	}
	list, err := a.Store.ListSessions(ctx, store.SessionFilter{})
	require.NoError(t, err)
	assert.Empty(t, list, "nothing unsigned was queued")

	// The rest of the main port without a token.
	for _, tc := range []struct {
		method, path string
		header       http.Header
		code         int
	}{
		{"GET", "/healthz", nil, http.StatusOK},
		{"GET", "/readyz", nil, http.StatusOK},
		{"GET", "/metrics", nil, http.StatusNotFound},
		{"POST", "/mcp", nil, http.StatusUnauthorized},
		{"POST", "/mcp", http.Header{"Authorization": {"Bearer not-a-token-0123456789"}}, http.StatusUnauthorized},
		{"GET", "/api/v1/sessions", nil, http.StatusUnauthorized},
		{"GET", "/r/forged", nil, http.StatusNotFound},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		for k, v := range tc.header {
			r.Header[k] = v
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		assert.Equal(t, tc.code, rec.Code, "%s %s", tc.method, tc.path)
	}
}
