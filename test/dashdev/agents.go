package main

import (
	"context"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// seedAgents configures two coding-agent CLIs in settings/agents, so the Run
// dialog's Engine select lists them next to "Default".
func seedAgents(ctx context.Context, cfg *config.Manager) error {
	_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjAgents, config.AgentSettings{
		Engines: map[string]config.EngineConfig{
			"claude-code": {Credential: "anthropic", Model: "claude-sonnet-5-5", Price: &config.Price{InputPerMTok: 3, OutputPerMTok: 15}},
			"codex":       {Credential: "openai", Model: "gpt-6.2-sol", Price: &config.Price{InputPerMTok: 5, OutputPerMTok: 25}},
		},
	}, "dev@localhost", "two coding-agent CLIs for the demo")
	return err
}
