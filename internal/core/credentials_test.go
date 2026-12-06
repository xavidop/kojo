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

// An engine's key, which carries its CLI's header, stays apart from a kit's
// or an MCP server's reference to the same credential and wins the hosts
// they share: one credential is sent one way on a host.
func TestMergeCredentialKeepsTheEnginesHeader(t *testing.T) {
	kit := sandbox.CredentialRef{Name: "anthropic", Hosts: []string{"api.anthropic.com", "mcp.example"}, Scope: "mcp"}
	engine := sandbox.CredentialRef{Name: "anthropic", Hosts: []string{"api.anthropic.com"}, Header: "x-api-key", Format: "%s"}
	other := sandbox.CredentialRef{Name: "openai", Hosts: []string{"api.openai.com"}}

	for _, c := range []struct {
		name string
		in   []sandbox.CredentialRef
		want []sandbox.CredentialRef
	}{
		{"engine after", []sandbox.CredentialRef{other, kit, engine}, []sandbox.CredentialRef{other,
			{Name: "anthropic", Hosts: []string{"mcp.example"}, Scope: "mcp"}, engine}},
		{"engine before", []sandbox.CredentialRef{engine, other, kit}, []sandbox.CredentialRef{engine, other,
			{Name: "anthropic", Hosts: []string{"mcp.example"}, Scope: "mcp"}}},
		{"kit on the engine's host only", []sandbox.CredentialRef{{Name: "anthropic", Hosts: []string{"api.anthropic.com"}}, engine},
			[]sandbox.CredentialRef{engine}},
		{"kit on the engine's host only, after", []sandbox.CredentialRef{engine, {Name: "anthropic", Hosts: []string{"api.anthropic.com"}}},
			[]sandbox.CredentialRef{engine}},
		{"same way merges", []sandbox.CredentialRef{engine, {Name: "anthropic", Hosts: []string{"proxy.example"}, Header: "x-api-key", Format: "%s"}},
			[]sandbox.CredentialRef{{Name: "anthropic", Hosts: []string{"api.anthropic.com", "proxy.example"}, Header: "x-api-key", Format: "%s"}}},
		{"no hosts kept", []sandbox.CredentialRef{{Name: "anthropic"}, engine}, []sandbox.CredentialRef{{Name: "anthropic"}, engine}},
	} {
		t.Run(c.name, func(t *testing.T) {
			kitHosts := append([]string(nil), kit.Hosts...)
			var got []sandbox.CredentialRef
			for _, r := range c.in {
				got = mergeCredential(got, r)
			}
			assert.Equal(t, c.want, got)
			assert.Equal(t, kitHosts, kit.Hosts, "the kit's host list is not written to")
		})
	}
}
