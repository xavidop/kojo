package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

func TestNamedCredentialResolvesPerHost(t *testing.T) {
	e := &Engine{NamedCredentials: map[string]config.NamedCredential{
		"anthropic": {Value: "k", Header: "x-api-key", Format: "%s"},
	}}
	got, err := e.Credentials().Resolve(context.Background(), "s1", sandbox.CredentialRef{Name: "anthropic", Hosts: []string{"api.anthropic.com"}})
	require.NoError(t, err)
	assert.Equal(t, []sandbox.HostCredential{{Name: "anthropic", Host: "api.anthropic.com", Header: "x-api-key", Value: "k", Placeholder: "kojo-placeholder-anthropic"}}, got)
}

func TestNamedCredentialNeedsHosts(t *testing.T) {
	e := &Engine{NamedCredentials: map[string]config.NamedCredential{"anthropic": {Value: "k"}}}
	_, err := e.Credentials().Resolve(context.Background(), "s1", sandbox.CredentialRef{Name: "anthropic"})
	require.ErrorContains(t, err, "anthropic")
}

func TestUnknownCredentialStillRefused(t *testing.T) {
	e := &Engine{}
	_, err := e.Credentials().Resolve(context.Background(), "s1", sandbox.CredentialRef{Name: "nope", Hosts: []string{"x"}})
	require.Error(t, err)
}

func TestForgeNameStillResolvesThroughTheForge(t *testing.T) {
	ctx := context.Background()
	f := forgetest.New("forgejo")
	repo := f.AddRepo("acme/widgets", "", nil)
	st := memory.New()
	ses, err := st.Enqueue(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Repo: repo.String(), Title: "t"})
	require.NoError(t, err)
	e := &Engine{Store: st, Forges: map[string]forge.Forge{"forgejo": f},
		NamedCredentials: map[string]config.NamedCredential{"anthropic": {Value: "k"}}}
	got, err := e.Credentials().Resolve(ctx, ses.ID, sandbox.CredentialRef{Name: "forgejo"})
	require.NoError(t, err)
	require.NotEmpty(t, got)
	for _, c := range got {
		assert.Equal(t, "forgejo", c.Name)
		assert.True(t, c.ReadOnly)
	}
}
