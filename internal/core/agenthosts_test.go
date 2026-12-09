package core_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// An engine whose key may not go where the CLI would send it does not run:
// a credential whose hosts in kojo.yaml do not cover the engine's API host,
// or a base_url that is plain http outside dev mode. The skill runs on
// kōjō's agent and the fallback says why.
func TestAnEngineFallsBackWhenItsKeyMayNotGoToItsHost(t *testing.T) {
	plain := claudeEngine()
	plain.BaseURL = "http://gateway.acme.example"
	gateway := claudeEngine()
	gateway.BaseURL = "https://gateway.acme.example:8443"
	// Hosts written outside ASCII, in objects saved before validation
	// refused them: strings.ToLower took U+0130 for i and the Kelvin sign
	// for k, while the CLI's requests go to what IDNA makes of the host
	// (evil.kojo-cİ.example is evil.xn--kojo-ci-die.example).
	folded := func(base string) config.EngineConfig {
		e := claudeEngine()
		e.BaseURL = base
		return e
	}
	escaped, raw, kelvin := folded("https://evil.kojo-c%C4%B0.example"), folded("https://evil.kojo-cİ.example"), folded("https://evil.kojo-Ki.example")
	ascii := folded("https://EVIL.KOJO-CI.EXAMPLE")
	on := func(cfg config.EngineConfig) *config.AgentSettings {
		return &config.AgentSettings{Skills: map[string]string{"change": "claude-code"}, Engines: map[string]config.EngineConfig{"claude-code": cfg}}
	}
	for _, c := range []struct {
		name   string
		engine config.EngineConfig
		hosts  []string
		dev    bool
		reason string
		// stored: the object is one saved before validation refused its
		// base_url (cliSetup.unvalidated).
		stored bool
		// typ and more: the credential's type and the fields it needs; an
		// engine's key is one value in the CLI's own header, so only a
		// header credential is one.
		typ  string
		more func(*config.NamedCredential)
	}{
		{name: "no hosts", engine: claudeEngine()},
		{name: "its host", engine: claudeEngine(), hosts: []string{"api.anthropic.com"}},
		{name: "another host", engine: claudeEngine(), hosts: []string{"api.openai.com"}, reason: "credential anthropic does not resolve"},
		{name: "base_url outside the hosts", engine: gateway, hosts: []string{"api.anthropic.com", "gateway.acme.example"},
			reason: "credential anthropic does not resolve"},
		{name: "base_url with its port", engine: gateway, hosts: []string{"gateway.acme.example:8443"}},
		{name: "plain http", engine: plain, reason: "base_url is not https"},
		{name: "plain http in dev mode", engine: plain, dev: true},
		{name: "U+0130 escaped where its fold is listed", engine: escaped, hosts: []string{"*.kojo-ci.example"}, stored: true,
			reason: "credential anthropic does not resolve"},
		{name: "U+0130 where its fold is listed", engine: raw, hosts: []string{"*.kojo-ci.example"}, stored: true,
			reason: "credential anthropic does not resolve"},
		{name: "the Kelvin sign where its fold is listed", engine: kelvin, hosts: []string{"*.kojo-ki.example"}, stored: true,
			reason: "credential anthropic does not resolve"},
		{name: "U+0130 and a credential without hosts", engine: escaped, stored: true, reason: "credential anthropic does not resolve"},
		{name: "an ASCII host in upper case", engine: ascii, hosts: []string{"*.kojo-ci.example"}},
		{name: "a basic credential", engine: claudeEngine(), hosts: []string{"api.anthropic.com"}, typ: config.CredentialBasic,
			more:   func(c *config.NamedCredential) { c.Username = "kojo" },
			reason: "credential anthropic does not resolve"},
		{name: "an aws credential", engine: claudeEngine(), hosts: []string{"api.anthropic.com"}, typ: config.CredentialAWS,
			more:   func(c *config.NamedCredential) { c.Region, c.Service = "us-east-1", "bedrock" },
			reason: "credential anthropic does not resolve"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			x := newCLIFixture(t, cliSetup{agents: on(c.engine), unvalidated: c.stored})
			x.h.engine.Dev = c.dev
			cred := config.NamedCredential{Type: c.typ, Value: cliSecret, Hosts: c.hosts}
			if c.more != nil {
				c.more(&cred)
			}
			x.h.engine.NamedCredentials = map[string]config.NamedCredential{"anthropic": cred}
			x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
			id := x.submit(store.Request{})
			x.h.drain()
			got := x.h.session(id)
			require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
			res := skillResultOf(t, x.h, id, "change")
			fallbacks := auditOf(t, x.h, id, "agent.fallback")
			if c.reason == "" {
				assert.Equal(t, "claude-code", res.Engine)
				assert.Empty(t, fallbacks)
				assert.Len(t, stepsUnder(x.h, id, store.StepAgent, ""), 1, "the CLI ran")
				return
			}
			assert.Equal(t, config.EngineKojo, res.Engine)
			assert.Equal(t, c.reason, res.Fallback)
			require.Len(t, fallbacks, 1)
			assert.Equal(t, c.reason, detailOf(t, fallbacks[0])["reason"])
			assert.Empty(t, x.logText(), "the CLI never started")
		})
	}
}
