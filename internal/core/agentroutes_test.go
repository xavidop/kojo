package core_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// A sandbox is created knowing the engine's credential, since sbx fixes
// credential routes then. Only for a skill that will run on the CLI: a skill
// that falls back to kōjō's agent for a reason known before the sandbox
// exists (tools the CLI cannot narrow, web tools it cannot turn off, a
// base_url the key may not go to) gets no route for a key it never uses.
func TestNoKeyRouteForASkillThatFallsBack(t *testing.T) {
	codex := config.EngineConfig{Credential: "openai", Model: "gpt-6.2-sol", Price: &config.EnginePrice{InputPerMTok: 1, OutputPerMTok: 1}}
	agy := config.EngineConfig{Credential: "gemini", Model: "gemini-3.8-flash-medium", Price: &config.EnginePrice{InputPerMTok: 1, OutputPerMTok: 1}}
	plain := claudeEngine()
	plain.BaseURL = "http://gateway.example.com"
	on := func(skill, engine string, cfg config.EngineConfig) *config.AgentSettings {
		return &config.AgentSettings{Skills: map[string]string{skill: engine}, Engines: map[string]config.EngineConfig{engine: cfg}}
	}
	cases := []struct {
		name, skill, credential, reason string
		agents                          *config.AgentSettings
	}{
		{name: "narrowing", skill: "look", credential: "openai", agents: on("look", "codex", codex),
			reason: "skill tools cannot be narrowed on codex"},
		{name: "web", skill: "change", credential: "gemini", agents: on("change", "agy", agy),
			reason: "web tools cannot be turned off on agy"},
		{name: "base_url", skill: "change", credential: "anthropic", agents: on("change", "claude-code", plain),
			reason: "base_url is not https"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			x := newCLIFixture(t, cliSetup{agents: c.agents})
			x.runs([]op{{"exit": 3}})
			id := x.submit(store.Request{Skill: c.skill})
			x.h.drain()
			res := skillResultOf(t, x.h, id, c.skill)
			require.Equal(t, c.reason, res.Fallback, "the skill fell back")
			require.NotEmpty(t, x.h.engine.NamedCredentials[c.credential].Value, "the credential exists, so only the decision keeps it out")

			pols := x.h.driver.Policies()
			require.NotEmpty(t, pols)
			for i, p := range pols {
				assert.Negative(t, credentialIndex(p.Policy, c.credential),
					"policy %d of the sandbox names the key of an engine that never runs there", i)
			}
		})
	}
}
