package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin"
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

// A kit's reference carries no use, and a cloud credential is for a url
// MCP server alone: a kit that names one gets the refusal and no value.
func TestAKitCannotNameACloudCredential(t *testing.T) {
	e := &Engine{NamedCredentials: map[string]config.NamedCredential{
		"gateway": {Type: config.CredentialAWS, Region: "us-east-1", Service: "execute-api", Hosts: []string{"gw.example"}},
	}}
	got, err := e.Credentials().Resolve(context.Background(), "s1", sandbox.CredentialRef{Name: "gateway", Hosts: []string{"gw.example"}})
	require.EqualError(t, err, "credential gateway is of type aws, which only a url MCP server can use, not a kit")
	assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err))
	assert.Empty(t, got)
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

// A kit and a command server's env that name one credential become one
// reference, which keeps the use of whichever came first. The two uses take
// the same types (internal/mcplogin), so the merged reference resolves, or
// is refused, as each would alone, in either order: the merge never sends a
// credential a way one of them may not.
func TestMergeCredentialAcrossAKitAndACommandServersEnv(t *testing.T) {
	hosts := []string{"a.example", "b.example"}
	creds := map[string]config.NamedCredential{
		"header":   {Value: "header-value-0123", Hosts: hosts},
		"basic":    {Type: config.CredentialBasic, Username: "kojo", Value: "basic-pass-0123", Hosts: hosts},
		"query":    {Type: config.CredentialQuery, Param: "k", Value: "query-value-0123", Hosts: hosts},
		"gateway":  {Type: config.CredentialAWS, Region: "us-east-1", Service: "execute-api", Hosts: hosts},
		"tools":    {Type: config.CredentialGoogle, Audience: "https://tools.example", Hosts: hosts},
		"graph":    {Type: config.CredentialAzure, Scope: "api://0000/.default", Hosts: hosts},
		"internal": {Type: config.CredentialClientCert, CertFile: "/etc/kojo/tls.crt", KeyFile: "/etc/kojo/tls.key", Hosts: hosts},
		"crm-app":  {Type: config.CredentialOAuthClient, ClientID: "abc", Value: "client-secret-0123", TokenHosts: []string{"auth.example"}, Hosts: hosts},
	}
	e := &Engine{NamedCredentials: creds}
	resolve := func(ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
		return e.Credentials().Resolve(context.Background(), "s1", ref)
	}
	for name := range creds {
		t.Run(name, func(t *testing.T) {
			kit := sandbox.CredentialRef{Name: name, Hosts: []string{"a.example"}}
			env := sandbox.CredentialRef{Name: name, Hosts: []string{"b.example"}, Use: sandbox.UseCommandEnv}
			_, kitErr := resolve(kit)
			_, envErr := resolve(env)
			require.Equal(t, kitErr == nil, envErr == nil, "a kit and a command server's env take the same types")
			for _, order := range [][]sandbox.CredentialRef{{kit, env}, {env, kit}} {
				var refs []sandbox.CredentialRef
				for _, r := range order {
					refs = mergeCredential(refs, r)
				}
				require.Len(t, refs, 1, "one reference")
				assert.Equal(t, order[0].Use, refs[0].Use, "with the first one's use")
				assert.ElementsMatch(t, hosts, refs[0].Hosts)
				got, err := resolve(refs[0])
				if kitErr != nil {
					require.Error(t, err)
					assert.Equal(t, mcplogin.Refused, mcplogin.KindOf(err))
					assert.Empty(t, got)
					continue
				}
				require.NoError(t, err)
				assert.Len(t, got, 2, "set on both hosts, as each would be on its own")
			}
		})
	}
}

// A credential that lists its hosts in kojo.yaml resolves for those hosts
// only, however the reference came about: an engine's key (a header of its
// own), a plugin's (git's fetch only), an MCP server's or a kit's.
func TestNamedCredentialKeepsToItsHosts(t *testing.T) {
	e := &Engine{NamedCredentials: map[string]config.NamedCredential{
		"anthropic": {Value: "the-value", Hosts: []string{"api.anthropic.com", "*.acme.example", "llm.internal:8443"}},
	}}
	resolve := func(ref sandbox.CredentialRef) ([]sandbox.HostCredential, error) {
		ref.Name = "anthropic"
		return e.Credentials().Resolve(context.Background(), "s1", ref)
	}
	for _, ref := range []sandbox.CredentialRef{
		{Hosts: []string{"api.anthropic.com"}},
		{Hosts: []string{"api.anthropic.com", "gw.acme.example", "llm.internal:8443"}},
		{Hosts: []string{"api.anthropic.com"}, Header: "x-api-key", Format: "%s"},
		{Hosts: []string{"git.acme.example"}, GitFetch: true},
	} {
		got, err := resolve(ref)
		require.NoError(t, err, "%v", ref.Hosts)
		assert.Len(t, got, len(ref.Hosts))
	}
	for _, ref := range []sandbox.CredentialRef{
		{Hosts: []string{"evil.example"}},
		// One host outside is enough: nothing resolves.
		{Hosts: []string{"api.anthropic.com", "evil.example"}},
		// A port is part of an entry.
		{Hosts: []string{"llm.internal"}},
		{Hosts: []string{"api.anthropic.com:8443"}},
		// A pattern wider than the credential's own.
		{Hosts: []string{"*.example"}},
		{Hosts: []string{"evil.example"}, Header: "x-api-key", Format: "%s"},
		{Hosts: []string{"github.com"}, GitFetch: true},
	} {
		got, err := resolve(ref)
		require.ErrorContains(t, err, "the credential anthropic may not be sent to", "%v", ref.Hosts)
		assert.NotContains(t, err.Error(), "the-value")
		assert.Empty(t, got)
	}
}
