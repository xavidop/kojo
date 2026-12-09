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
	audit := &skills.Skill{Meta: skills.Meta{Name: "audit", Confidential: true}}
	set := &skills.Set{Skills: map[string]*skills.Skill{"audit": audit, "probe": {Meta: skills.Meta{Name: "probe"}}}}
	unset, offCfg, onCfg := manager(t, nil), manager(t, &off), manager(t, &on)
	offered := func(cfg *config.Manager, sk *skills.Skill, change func(*store.Request)) bool {
		req := store.Request{Surface: "cli", Kind: store.KindManual, Actor: store.Actor{ID: "ana", Trusted: true}}
		if change != nil {
			change(&req)
		}
		r := &run{e: &Engine{Config: cfg}, ses: &store.Session{Request: req}, st: &state{}, set: set}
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
	assert.False(t, offered(unset, audit, nil), "a confidential skill")

	// Once a confidential skill's result is in the session, the session is
	// confidential: neither the orchestrator nor a later subagent gets the
	// tool. A non-confidential skill's result changes nothing.
	after := func(results ...string) *run {
		st := &state{}
		for _, name := range results {
			st.Results = append(st.Results, SkillResult{Skill: name})
		}
		return &run{e: &Engine{Config: unset}, set: set, st: st,
			ses: &store.Session{Request: store.Request{Surface: "cli", Kind: store.KindManual, Actor: store.Actor{ID: "ana", Trusted: true}}}}
	}
	assert.True(t, after("probe").flagsOffered(nil), "after a skill that is not confidential, the orchestrator")
	assert.True(t, after("probe").flagsOffered(sub), "after a skill that is not confidential, a subagent")
	assert.False(t, after("probe", "audit").flagsOffered(nil), "after a confidential skill, the orchestrator")
	assert.False(t, after("audit", "probe").flagsOffered(sub), "after a confidential skill, a later subagent")

	// Without a checkpoint there is nowhere to keep the session's bound.
	noState := &run{e: &Engine{Config: unset}, set: set,
		ses: &store.Session{Request: store.Request{Surface: "cli", Kind: store.KindManual, Actor: store.Actor{ID: "ana", Trusted: true}}}}
	assert.False(t, noState.flagsOffered(sub), "a run without a checkpoint")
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
