package core_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
)

// On a driver that fixes a sandbox's credentials when it creates it (sbx), a
// plugin that names a credential cannot be fetched: the fetch's policy is
// refused. That is the same in every sandbox, so the session fails once,
// with what to change, instead of being tried again in a new sandbox, which
// is what the driver's words suggest.
func TestAPluginCredentialTheDriverCannotAddFailsOnce(t *testing.T) {
	review, ref := pluginRepo(t, map[string]string{"plugin.json": "{}\n"})
	engine := claudeEngine()
	engine.Plugins = []config.AgentPlugin{{Name: "review", Source: "github.com/acme/review-plugin", Ref: ref, Credential: "plugins-token"}}
	x := newCLIFixture(t, cliSetup{agents: &config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": engine}}})
	x.h.engine.NamedCredentials["plugins-token"] = config.NamedCredential{Value: pluginSecret}
	x.servePlugins(map[string]string{"https://github.com/acme/review-plugin.git": review})
	x.hooks.apply = func(sb sandbox.Sandbox, ctx context.Context, p sandbox.Policy) error {
		if credentialIndex(p, "plugins-token") >= 0 {
			// As the sbx driver answers.
			return fmt.Errorf(`sbx: credential "plugins-token" on github.com is not in the kit sandbox sb1 was created with: %w`, sandbox.ErrCredentialFixed)
		}
		return sb.ApplyPolicy(ctx, p)
	}
	x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionFailed, got.Status)
	assert.Contains(t, got.Error, "plugin review of claude-code names the credential plugins-token")
	assert.Contains(t, got.Error, "fetch the plugin from a source that needs no credential, or use another sandbox driver")
	assert.NotContains(t, got.Error, "new sandbox", "a new sandbox would refuse it too")
	assert.Len(t, stepsByName(x.h, id, "agent plugin review"), 1, "the fetch is not tried again")
	assert.Empty(t, stepsUnder(x.h, id, store.StepAgent, ""), "no CLI ran")
}

// A plugin whose credential kojo.yaml would refuse for it (hosts that do not
// cover the plugin's host, or a type kojo-proxy cannot set) fails the
// session once, before any fetch, with kōjō's reason: it is refused the same
// way in every sandbox.
func TestAPluginCredentialRefusedForItsHostFailsOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		cred config.NamedCredential
		says string
	}{
		{"hosts that leave out the plugin's host", config.NamedCredential{Value: pluginSecret, Hosts: []string{"gitlab.example"}}, "github.com"},
		{"a type kojo-proxy cannot set", config.NamedCredential{Type: config.CredentialQuery, Param: "key", Value: pluginSecret}, "plugins-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			review, ref := pluginRepo(t, map[string]string{"plugin.json": "{}\n"})
			engine := claudeEngine()
			engine.Plugins = []config.AgentPlugin{{Name: "review", Source: "github.com/acme/review-plugin", Ref: ref, Credential: "plugins-token"}}
			x := newCLIFixture(t, cliSetup{agents: &config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
				Engines: map[string]config.EngineConfig{"claude-code": engine}}})
			x.h.engine.NamedCredentials["plugins-token"] = tc.cred
			x.servePlugins(map[string]string{"https://github.com/acme/review-plugin.git": review})
			x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
			id := x.submit(store.Request{})
			x.h.drain()

			got := x.h.session(id)
			require.Equal(t, store.SessionFailed, got.Status)
			assert.Contains(t, got.Error, "plugin review of claude-code")
			assert.Contains(t, got.Error, tc.says)
			assert.NotContains(t, got.Error, pluginSecret)
			assert.Empty(t, stepsByName(x.h, id, "agent plugin review"), "nothing is fetched")
			assert.Empty(t, stepsUnder(x.h, id, store.StepAgent, ""), "no CLI ran")
		})
	}
}
