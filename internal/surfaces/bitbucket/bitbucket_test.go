package bitbucket

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

func TestNew(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		cfg  config.Bitbucket
		opts []Option
		want string
	}{
		"no workspace":      {config.Bitbucket{Token: "t"}, nil, "workspace is required"},
		"workspace path":    {config.Bitbucket{Workspace: "acme/widgets", Token: "t"}, nil, "not a workspace ID"},
		"no token":          {config.Bitbucket{Workspace: "acme"}, nil, "token is required"},
		"API URL not http":  {config.Bitbucket{Workspace: "acme", Token: "t"}, []Option{WithAPIURL("ftp://x/2.0")}, "not an http(s) URL"},
		"API URL with user": {config.Bitbucket{Workspace: "acme", Token: "t"}, []Option{WithAPIURL("https://u:p@x/2.0")}, "not an http(s) URL"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(tc.cfg, tc.opts...)
			require.ErrorContains(t, err, tc.want)
		})
	}
	f, err := New(config.Bitbucket{Workspace: "acme", Token: " tok ", WebhookSecret: "s"})
	require.NoError(t, err)
	assert.Equal(t, "bitbucket", f.Name())
	assert.Equal(t, "https://api.bitbucket.org/2.0", f.api)
	assert.Equal(t, "tok", f.token)
}

func TestBotLoginIsTheAccountID(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	for range 3 {
		login, err := f.BotLogin(t.Context())
		require.NoError(t, err)
		assert.Equal(t, testBot, login)
	}
	assert.Equal(t, 1, api.count("GET /user"), "the account is read once")

	api2, g := newFake(t)
	api2.json("GET /user", 200, obj{"type": "app_user", "uuid": testBotUUID})
	login, err := g.BotLogin(t.Context())
	require.NoError(t, err)
	assert.Equal(t, testBotUUID, login, "an account without an account ID goes by its UUID")

	api3, h := newFake(t)
	api3.json("GET /user", 401, obj{"type": "error", "error": obj{"message": "Token is invalid or not supported for this endpoint."}})
	_, err = h.BotLogin(t.Context())
	require.ErrorIs(t, err, forge.ErrUnauthorized)
	assert.ErrorContains(t, err, "Token is invalid")
}

func TestCloneCredentials(t *testing.T) {
	t.Parallel()
	fake, f := newFake(t)
	creds, err := f.CloneCredentials(t.Context(), testRepo)
	require.NoError(t, err)
	require.Len(t, creds, 2)

	git, api := creds[0], creds[1]
	assert.Equal(t, "bitbucket.org", git.Host)
	assert.Equal(t, "Authorization", git.Header)
	raw, err := base64.StdEncoding.DecodeString(git.Value[len("Basic "):])
	require.NoError(t, err)
	assert.Equal(t, "x-bitbucket-api-token-auth:"+testToken, string(raw))
	assert.Equal(t, fake.srv.Listener.Addr().String(), api.Host, "the API host, here the fake's, with its port")
	assert.Equal(t, "Bearer "+testToken, api.Value)
	assert.True(t, git.GitFetch, "bitbucket.org serves git")
	assert.False(t, api.GitFetch, "the API host serves only the API: a POST there is a write")
	for _, c := range creds {
		assert.Equal(t, Name, c.Name)
		assert.Equal(t, sandbox.Placeholder(Name), c.Placeholder)
		assert.True(t, c.ReadOnly, "the proxy sets it only on requests that cannot write")
		assert.True(t, c.Expires.IsZero())
	}

	_, err = f.CloneCredentials(t.Context(), forge.Repo{Forge: Name, Path: "acme"})
	require.Error(t, err)
}

func TestCheck(t *testing.T) {
	t.Parallel()
	api, f := newFake(t)
	api.json("GET /repositories/acme", 200, obj{"values": []any{}})
	require.NoError(t, f.Check(t.Context()))

	api.json("GET /repositories/acme", 403, obj{"type": "error", "error": obj{"message": "Forbidden"}})
	err := f.Check(t.Context())
	require.ErrorContains(t, err, "cannot list the repositories of workspace acme")

	api2, g := newFake(t)
	api2.json("GET /user", 401, obj{"type": "error", "error": obj{"message": "Unauthorized"}})
	g.secret = nil
	err = g.Check(t.Context())
	require.ErrorContains(t, err, "cannot authenticate")
	require.ErrorContains(t, err, "read:user:bitbucket")
	require.ErrorContains(t, err, "webhook_secret is empty")
}
