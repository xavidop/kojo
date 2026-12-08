package core

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// Each rule of flagsOffered on its own: a history eval is always a dry run
// when it comes through Submit, and feedback, improve and curate sessions
// are started by kōjō, so a session-level test cannot tell those rules
// apart.
func TestFlagsOfferedTakesEachRule(t *testing.T) {
	ctx := context.Background()
	manager := func(t *testing.T, flags *bool) *config.Manager {
		t.Helper()
		cfg := config.NewManager(memory.New(), slog.New(slog.DiscardHandler))
		require.NoError(t, cfg.Load(ctx))
		if flags != nil {
			_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Flags: flags}, "test", "")
			require.NoError(t, err)
		}
		return cfg
	}
	off, on := false, true
	unset, offCfg, onCfg := manager(t, nil), manager(t, &off), manager(t, &on)
	offered := func(cfg *config.Manager, sk *skills.Skill, change func(*store.Request)) bool {
		req := store.Request{Surface: "cli", Kind: store.KindManual, Actor: store.Actor{ID: "ana", Trusted: true}}
		if change != nil {
			change(&req)
		}
		r := &run{e: &Engine{Config: cfg}, ses: &store.Session{Request: req}}
		return r.flagsOffered(sk)
	}
	sub := &skills.Skill{Meta: skills.Meta{Name: "probe"}}

	assert.True(t, offered(unset, nil, nil), "the orchestrator of a trusted request, flags unset")
	assert.True(t, offered(unset, sub, nil), "a subagent of one")
	assert.True(t, offered(onCfg, sub, nil), "flags: true")
	for _, kind := range []string{store.KindMention, store.KindChat, store.KindSchedule, store.KindTicket, store.KindCampaign,
		store.KindAlert, store.KindBranchRed, store.KindCheckFailed} {
		assert.True(t, offered(unset, sub, func(r *store.Request) { r.Kind = kind }), kind)
	}

	assert.False(t, offered(offCfg, nil, nil), "flags: false, the orchestrator")
	assert.False(t, offered(offCfg, sub, nil), "flags: false, a subagent")
	assert.False(t, offered(unset, &skills.Skill{Meta: skills.Meta{Name: "audit", Confidential: true}}, nil), "a confidential skill")
	for name, change := range map[string]func(*store.Request){
		"untrusted":            func(r *store.Request) { r.Actor.Trusted = false },
		"a dry run":            func(r *store.Request) { r.DryRun = true },
		"a history eval":       func(r *store.Request) { r.History = &store.HistoryRequest{} },
		"a confidential issue": func(r *store.Request) { r.Confidential = true },
		"feedback":             func(r *store.Request) { r.Kind = store.KindFeedback },
		"improve":              func(r *store.Request) { r.Kind = store.KindImprove },
		"curate":               func(r *store.Request) { r.Kind = store.KindCurate },
	} {
		assert.False(t, offered(unset, nil, change), "%s, the orchestrator", name)
		assert.False(t, offered(unset, sub, change), "%s, a subagent", name)
	}
}
