package github

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

func TestManifest(t *testing.T) {
	t.Parallel()
	raw, err := Manifest("https://kojo.example.com/", ManifestOptions{
		Name: "kojo-acme", RedirectURL: "http://127.0.0.1:8123/callback",
	})
	require.NoError(t, err)

	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	assert.Equal(t, "kojo-acme", m["name"])
	assert.Equal(t, "https://kojo.example.com", m["url"])
	assert.Equal(t, map[string]any{"url": "https://kojo.example.com/webhooks/github", "active": true}, m["hook_attributes"])
	assert.Equal(t, "http://127.0.0.1:8123/callback", m["redirect_url"])
	assert.Equal(t, false, m["public"])
	assert.Equal(t, map[string]any{
		"contents": "write", "issues": "write", "pull_requests": "write",
		"checks": "read", "statuses": "read", "metadata": "read", "administration": "read",
	}, m["default_permissions"], "nothing beyond what kōjō needs")
	assert.ElementsMatch(t, []any{
		"issue_comment", "pull_request_review_comment", "pull_request_review", "issues", "pull_request", "check_run", "check_suite", "push",
	}, m["default_events"])

	raw, err = Manifest("https://kojo.example.com", ManifestOptions{Public: true})
	require.NoError(t, err)
	m = nil
	require.NoError(t, json.Unmarshal(raw, &m))
	assert.Equal(t, "kojo", m["name"])
	assert.Equal(t, true, m["public"])
	assert.NotContains(t, m, "redirect_url")

	for _, bad := range []string{"", "kojo.example.com", "ftp://kojo.example.com"} {
		_, err := Manifest(bad, ManifestOptions{})
		require.ErrorContains(t, err, "not an http(s) URL", bad)
	}
}

func TestManifestFormURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		base, org, state string
		want             string
	}{
		{"", "", "", "https://github.com/settings/apps/new"},
		{"", "", "x y", "https://github.com/settings/apps/new?state=x+y"},
		{"", "acme", "abc", "https://github.com/organizations/acme/settings/apps/new?state=abc"},
		{"https://ghe.example.com/api/v3", "acme", "abc", "https://ghe.example.com/organizations/acme/settings/apps/new?state=abc"},
		{"https://api.acme.ghe.com", "", "abc", "https://acme.ghe.com/settings/apps/new?state=abc"},
	}
	for _, tt := range tests {
		got, err := ManifestFormURL(tt.base, tt.org, tt.state)
		require.NoError(t, err)
		assert.Equal(t, tt.want, got)
	}
	_, err := ManifestFormURL("nope", "", "")
	require.Error(t, err)
}

func TestExchangeManifestCode(t *testing.T) {
	t.Parallel()
	api, _ := newFake(t)
	_, keyPEM := testKey()
	api.handle("POST /app-manifests/c0de%2F1/conversions", func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"), "the code is the only credential")
		reply(w, 201, obj{
			"id": 4242, "slug": "kojo-acme", "name": "Kojo Acme", "owner": obj{"login": "acme"},
			"html_url": "https://github.com/apps/kojo-acme", "pem": keyPEM, "webhook_secret": "whsec",
			"client_id": "Iv1.abc", "client_secret": "shh",
		})
	})

	creds, err := ExchangeManifestCode(t.Context(), api.srv.URL, "c0de/1", WithHTTPClient(api.srv.Client()))
	require.NoError(t, err)
	assert.Equal(t, &AppCredentials{
		AppID: "4242", Slug: "kojo-acme", Name: "Kojo Acme", Owner: "acme",
		HTMLURL: "https://github.com/apps/kojo-acme", PrivateKey: keyPEM, WebhookSecret: "whsec",
		ClientID: "Iv1.abc", ClientSecret: "shh",
	}, creds)

	// What comes back is enough to build a working adapter.
	f, err := New(config.GitHub{AppID: creds.AppID, PrivateKey: creds.PrivateKey, WebhookSecret: creds.WebhookSecret, BaseURL: api.srv.URL},
		WithAppSlug(creds.Slug), WithHTTPClient(api.srv.Client()))
	require.NoError(t, err)
	login, err := f.BotLogin(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "kojo-acme[bot]", login)
	assert.Equal(t, 0, api.count("GET /app"), "WithAppSlug saves the lookup")

	_, err = ExchangeManifestCode(t.Context(), api.srv.URL, "expired", WithHTTPClient(api.srv.Client()))
	require.ErrorIs(t, err, forge.ErrNotFound)
	_, err = ExchangeManifestCode(t.Context(), api.srv.URL, " ")
	require.ErrorContains(t, err, "code is empty")

	api.json("POST /app-manifests/half/conversions", 201, obj{"id": 1})
	_, err = ExchangeManifestCode(t.Context(), api.srv.URL, "half", WithHTTPClient(api.srv.Client()))
	require.ErrorContains(t, err, "no App ID or private key")
}

func TestCheck(t *testing.T) {
	t.Parallel()
	full := obj{
		"contents": "write", "issues": "write", "pull_requests": "write", "checks": "read",
		"statuses": "read", "metadata": "read", "administration": "read",
	}
	events := []string{"issue_comment", "pull_request_review_comment", "pull_request_review", "issues", "pull_request", "check_run", "check_suite", "push"}

	t.Run("everything in place", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		// More than asked for is fine.
		perms := obj{"workflows": "write"}
		for k, v := range full {
			perms[k] = v
		}
		perms["administration"] = "write"
		api.json("GET /app", 200, obj{"slug": "kojo", "permissions": perms, "events": append([]string{"star"}, events...)})
		api.json("GET /app/installations", 200, []obj{{"id": 7, "account": obj{"login": "acme"}, "permissions": full}})
		require.NoError(t, f.Check(t.Context()))
	})

	t.Run("every gap is reported", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		f.secret = nil
		api.json("GET /app", 200, obj{
			"slug":        "kojo",
			"permissions": obj{"contents": "read", "issues": "write", "pull_requests": "write", "metadata": "read", "statuses": "read", "administration": "read"},
			"events":      []string{"issue_comment", "issues", "pull_request", "push", "pull_request_review_comment", "pull_request_review"},
		})
		stale := obj{"contents": "write", "issues": "read", "pull_requests": "write", "checks": "read", "metadata": "read", "statuses": "read"}
		api.json("GET /app/installations", 200, []obj{
			{"id": 7, "account": obj{"login": "acme"}, "permissions": stale},
			{"id": 8, "account": obj{"login": "paused"}, "permissions": obj{}, "suspended_at": "2026-01-01T00:00:00Z"},
		})
		err := f.Check(t.Context())
		require.Error(t, err)
		lines := strings.Split(err.Error(), "\n")
		assert.Equal(t, []string{
			"github: webhook_secret is empty: every delivery is rejected",
			"github: the App lacks the permission contents:write (has read)",
			"github: the App lacks the permission checks:read (has none)",
			"github: the App is not subscribed to the check_run event",
			"github: the App is not subscribed to the check_suite event",
			"github: the installation on acme has not accepted the permission issues:write (has read)",
			"github: the installation on acme has not accepted the permission administration:read (has none)",
		}, lines)
	})

	t.Run("wrong key", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.json("GET /app", 401, obj{"message": "A JSON web token could not be decoded"})
		err := f.Check(t.Context())
		require.ErrorIs(t, err, forge.ErrUnauthorized)
		assert.ErrorContains(t, err, "cannot authenticate as App 4242")
	})

	t.Run("unreachable", func(t *testing.T) {
		t.Parallel()
		api, f := newFake(t)
		api.srv.Close()
		err := f.Check(t.Context())
		require.Error(t, err)
		assert.NotErrorIs(t, err, forge.ErrUnauthorized)
	})
}
