package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const flagTool = "flag_knowledge"

// flagProbe is a skill that needs no sandbox. listed says whether its own
// tools name flag_knowledge; confidential marks the skill so.
func flagProbe(name string, listed, confidential bool) string {
	tools := "[memory_search]"
	if listed {
		tools = "[memory_search, flag_knowledge]"
	}
	extra := ""
	if confidential {
		extra = "confidential: true\n"
	}
	return fmt.Sprintf("---\nname: %s\ndescription: Look something up.\nmodel_tier: strong\ntools: %s\n%s---\n\nLook it up.\n", name, tools, extra)
}

func putProbe(h *harness, listed, confidential bool) {
	h.putSkill("probe", map[string]string{"SKILL.md": flagProbe("probe", listed, confidential), "goals.yaml": "max_attempts: 1\n"})
}

// recorded is what a mock model replays, as the harness reads it.
func recorded(t *testing.T, recs ...models.Recording) string {
	t.Helper()
	b, err := yaml.Marshal(recs)
	require.NoError(t, err)
	return string(b)
}

// flagTurn is a model turn that calls flag_knowledge once with each set of
// arguments.
func flagTurn(calls ...map[string]any) models.Turn {
	var turn models.Turn
	for _, in := range calls {
		turn.ToolCalls = append(turn.ToolCalls, models.RecordedCall{Name: flagTool, Input: in})
	}
	return turn
}

// aFlag says AGENTS.md is wrong about what.
func aFlag(what string) map[string]any {
	return map[string]any{"kind": "wrong", "about": "repository", "subject": "AGENTS.md", "what": what}
}

// replay makes h's models answer with recordings.
func replay(t *testing.T, h *harness, recordings string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rec.yaml"), []byte(recordings), 0o644))
	gw, err := models.New(context.Background(), models.Options{Config: config.Models{Recordings: dir, Tiers: tiers()},
		Getenv: func(string) string { return "" }})
	require.NoError(t, err)
	h.engine.Models = gw
}

func flagsOf(t *testing.T, h *harness, sessionID string) []store.Flag {
	t.Helper()
	list, err := h.store.ListFlags(context.Background(), store.FlagFilter{SessionID: sessionID})
	require.NoError(t, err)
	return list
}

func allFlags(t *testing.T, h *harness) []store.Flag {
	t.Helper()
	list, err := h.store.ListFlags(context.Background(), store.FlagFilter{})
	require.NoError(t, err)
	return list
}

// lastResults are the answers the last of reqs carries: those of the turn
// before it.
func lastResults(t *testing.T, reqs []models.Request) []models.ToolResult {
	t.Helper()
	require.NotEmpty(t, reqs)
	msgs := reqs[len(reqs)-1].Messages
	require.NotEmpty(t, msgs)
	return msgs[len(msgs)-1].ToolResults
}

// runProbe submits req for the probe skill, by ana, trusted unless req says
// otherwise, and runs it.
func runProbe(t *testing.T, h *harness, req store.Request) string {
	t.Helper()
	req.Surface = "cli"
	if req.Kind == "" {
		req.Kind = store.KindManual
	}
	if req.Skill == "" {
		req.Skill = "probe"
	}
	if req.Text == "" {
		req.Text = "How do the tests run?"
	}
	if req.Actor.ID == "" {
		req.Actor = store.Actor{ID: "ana", Trusted: true}
	}
	ses, err := h.engine.Submit(context.Background(), req)
	require.NoError(t, err)
	h.drain()
	return ses.ID
}

const flagged = `{"flagged":true}`

// A subagent of a trusted request is given flag_knowledge though its skill
// does not list it. The flag records who raised it, where and about what;
// the audit entry and the metric carry its kind and what it is about, never
// its text.
func TestFlagFromASubagent(t *testing.T) {
	f, _ := newForge(t)
	what := "AGENTS.md says the tests run with sh test.sh; they run with make test."
	h := newHarness(t, recorded(t, models.Recording{Purpose: "subagent:probe", Turns: []models.Turn{
		flagTurn(map[string]any{"kind": "wrong", "about": "repository", "subject": "AGENTS.md", "what": what,
			"correction": "Run make test.", "how_known": "sh test.sh: exit 127"}),
		{Text: "Flagged AGENTS.md."},
	}}), map[string]forge.Forge{"forgejo": f}, nil)
	enableRepo(t, h, config.RepoEntry{})
	putProbe(h, false, false)
	reg := prometheus.NewRegistry()
	h.engine.Metrics = core.NewMetrics(reg)
	gw := watch(h)

	id := runProbe(t, h, store.Request{Repo: repoID})
	got := h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	reqs := gw.requests("subagent:probe")
	require.Len(t, reqs, 2)
	assert.Contains(t, toolNames(reqs[0]), flagTool, "given though the skill does not list it")
	assert.JSONEq(t, flagged, toolResult(reqs[1], flagTool))

	steps := toolSteps(h, id, flagTool)
	require.Len(t, steps, 1, "the call is a tool step")
	assert.Equal(t, "ok", steps[0].Status)

	flags := flagsOf(t, h, id)
	require.Len(t, flags, 1)
	fl := flags[0]
	assert.True(t, strings.HasPrefix(fl.ID, "flag"), fl.ID)
	assert.False(t, fl.CreatedAt.IsZero())
	fl.ID, fl.CreatedAt = "", time.Time{}
	assert.Equal(t, store.Flag{Repo: repoID, Skill: "probe", Status: store.FlagOpen, Scope: store.RepoScope(repoID),
		SessionID: id, StepID: steps[0].ID, RequestKind: store.KindManual, Engine: "kojo",
		Kind: "wrong", About: "repository", Subject: "AGENTS.md", What: what, Correction: "Run make test.", HowKnown: "sh test.sh: exit 127"}, fl)

	entries := audits(t, h, "knowledge.flag")
	require.Len(t, entries, 1)
	assert.Equal(t, "probe", entries[0].Target)
	assert.Equal(t, id, entries[0].SessionID)
	assert.JSONEq(t, `{"kind":"wrong","about":"repository","subject":"AGENTS.md"}`, string(entries[0].Detail))
	for _, text := range []string{what, "make test", "exit 127"} {
		assert.NotContains(t, string(entries[0].Detail), text, "the flag's text is not audited")
	}

	assert.Equal(t, 1.0, counter(t, reg, "kojo_knowledge_flags_total", map[string]string{"about": "repository", "kind": "wrong"}))
}

// A coding-agent CLI flags through the bridge like any of kōjō's tools: the
// bridge's call is the one step, and the flag names the engine.
func TestFlagThroughTheBridge(t *testing.T) {
	x := newCLIFixture(t, cliSetup{})
	flag := map[string]any{"kind": "missing", "about": "repository", "subject": "lib/mean.sh", "what": "Nothing says what lib/mean.sh prints."}
	ops := []op{
		claudeInit(),
		claudeTurn("m0", "Noting what is missing.", 100, 20, toolUse("f1", "mcp__kojo__flag_knowledge", flag)),
		callOp(flagTool, flag),
		claudeToolResult("f1", flagged),
	}
	x.runs(append(ops, writeMean(meanRight, "Wrote lib/mean.sh.")[1:]...))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 1)
	steps := toolSteps(x.h, id, flagTool)
	require.Len(t, steps, 1, "the bridge's call is the one step: the stream's mcp__kojo__flag_knowledge makes none")
	assert.Equal(t, runs[0].ID, steps[0].ParentID, "under the run")
	assert.Empty(t, toolSteps(x.h, id, "mcp__kojo__flag_knowledge"))

	flags := flagsOf(t, x.h, id)
	require.Len(t, flags, 1)
	assert.Equal(t, "claude-code", flags[0].Engine)
	assert.Equal(t, "change", flags[0].Skill)
	assert.Equal(t, steps[0].ID, flags[0].StepID)
	assert.Equal(t, store.RepoScope(fuRepoID), flags[0].Scope)
	assert.Contains(t, x.logText(), flagged, "the CLI got the answer")
	assert.Len(t, checkpointKeys(t, got), 1, "the run's flag is in the checkpoint after the run")
}

// checkpointKeys are the flag keys a session's checkpoint holds.
func checkpointKeys(t *testing.T, ses *store.Session) []string {
	t.Helper()
	var cp struct {
		FlagKeys []string `json:"flag_keys"`
	}
	require.NoError(t, json.Unmarshal(ses.Checkpoint, &cp))
	return cp.FlagKeys
}

// bridgeFlags is a turn of Claude Code that calls flag_knowledge through
// the bridge once for each set of arguments, the calls, and their answers.
func bridgeFlags(answers []string, calls ...map[string]any) []op {
	var uses []map[string]any
	var ops []op
	for i, in := range calls {
		id := fmt.Sprintf("f%d", i)
		uses = append(uses, toolUse(id, "mcp__kojo__flag_knowledge", in))
		ops = append(ops, callOp(flagTool, in), claudeToolResult(id, answers[i]))
	}
	return append([]op{claudeInit(), claudeTurn("m0", "Noting what is wrong.", 100, 20, uses...)}, ops...)
}

// A CLI's flags through the bridge count toward the session's twenty, with
// the session's earlier flags, while it runs and after: the orchestrator
// made 17, the run makes 3 more, its repeat of an earlier flag and of its
// own are known, and the 21st, during the run and after it, is refused.
func TestTheBridgesFlagsCountTowardTheSession(t *testing.T) {
	orchestratorFlags := func(from, n int) models.Turn {
		var calls []map[string]any
		for i := from; i < from+n; i++ {
			calls = append(calls, aFlag(fmt.Sprintf("Fact %d is wrong.", i)))
		}
		return flagTurn(calls...)
	}
	x := newCLIFixture(t, cliSetup{recordings: recorded(t, models.Recording{Purpose: "orchestrator", Turns: []models.Turn{
		orchestratorFlags(0, 17),
		{ToolCalls: []models.RecordedCall{{Name: "delegate", Input: map[string]any{"skill": "change", "task": "Write lib/mean.sh."}}}},
		orchestratorFlags(21, 1),
		{Text: "lib/mean.sh is written."},
	}})})
	already, enough := `{"flagged":false,"note":"already flagged in this session"}`, `{"flagged":false,"note":"enough flags for this run"}`
	calls := []map[string]any{aFlag("Fact 3 is wrong."), aFlag("Fact 17 is wrong."), aFlag("fact 17 is WRONG"),
		aFlag("Fact 18 is wrong."), aFlag("Fact 19 is wrong."), aFlag("Fact 20 is wrong.")}
	answers := []string{already, flagged, already, flagged, flagged, enough}
	x.runs(append(bridgeFlags(answers, calls...), writeMean(meanRight, "Wrote lib/mean.sh.")[1:]...))
	gw := watch(x.h)
	ses := x.submitToOrchestrator()
	x.h.drain()

	got := x.h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	flags := flagsOf(t, x.h, ses.ID)
	assert.Len(t, flags, 20)
	byEngine := map[string]int{}
	for _, fl := range flags {
		byEngine[fl.Engine]++
	}
	assert.Equal(t, map[string]int{"kojo": 17, "claude-code": 3}, byEngine)
	l := x.logText()
	assert.Equal(t, 2, strings.Count(l, "already flagged in this session"), "a flag made before the run, and one made in it")
	assert.Equal(t, 1, strings.Count(l, "enough flags for this run"), "the session's 21st, during the run")
	orch := gw.requests("orchestrator")
	require.Len(t, orch, 4)
	results := lastResults(t, orch)
	require.Len(t, results, 1)
	assert.JSONEq(t, enough, string(results[0].Output), "the 21st, after the run")
	assert.Len(t, checkpointKeys(t, got), 20)
}

// A run that ends cancelled still leaves its flags' keys in the checkpoint,
// written when the run ends: the sandbox is destroyed before the session's
// own last checkpoint, and the keys are in the store by then.
func TestABridgeFlagOfACancelledRunIsCheckpointed(t *testing.T) {
	ctx := context.Background()
	x := newCLIFixture(t, cliSetup{})
	core.SetHeartbeat(x.h.engine, 100*time.Millisecond)
	flag := map[string]any{"kind": "missing", "about": "repository", "subject": "lib/mean.sh", "what": "Nothing says what lib/mean.sh prints."}
	x.runs(append(bridgeFlags([]string{flagged}, flag), op{"sleep": "30s"}))
	id := x.submit(store.Request{})
	var mu sync.Mutex
	var atDestroy []string
	destroyed := false
	x.hooks.destroy = func(string) {
		mu.Lock()
		defer mu.Unlock()
		if destroyed {
			return
		}
		destroyed = true
		if ses, err := x.h.store.GetSession(ctx, id); err == nil {
			var cp struct {
				FlagKeys []string `json:"flag_keys"`
			}
			_ = json.Unmarshal(ses.Checkpoint, &cp)
			atDestroy = cp.FlagKeys
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := x.h.engine.RunOne(ctx)
		done <- err
	}()
	require.Eventually(t, func() bool {
		list, err := x.h.store.ListFlags(ctx, store.FlagFilter{SessionID: id})
		return err == nil && len(list) == 1
	}, 30*time.Second, 20*time.Millisecond, "the CLI flagged")
	require.NoError(t, x.h.store.RequestCancel(ctx, id))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end within 10s of its cancellation")
	}
	got := x.h.session(id)
	require.Equal(t, store.SessionCancelled, got.Status)
	assert.Len(t, checkpointKeys(t, got), 1)
	mu.Lock()
	defer mu.Unlock()
	require.True(t, destroyed)
	assert.Len(t, atDestroy, 1, "checkpointed when the run ended")
}

// The orchestrator and the planner are offered the tool too. The
// orchestrator's call makes a step of its own, and its flag names no skill.
func TestFlagFromTheOrchestratorAndThePlanner(t *testing.T) {
	f, repo := newForge(t)
	issue := f.AddIssue(repo, forge.Issue{Title: "add returns the wrong sum", Body: "2 + 3 gives -1", Author: "ana", Labels: []string{"kojo:plan"}})
	h := newHarness(t, recorded(t,
		models.Recording{Purpose: "orchestrator", Turns: []models.Turn{
			flagTurn(map[string]any{"kind": "missing", "about": "memory", "what": "No memory says how the adder is tested."}),
			{ToolCalls: []models.RecordedCall{{Name: "delegate", Input: map[string]any{"skill": "fix-add", "task": "Fix add.sh."}}}},
			{Text: "Fixed."},
		}},
		models.Recording{Purpose: "plan:fix-add", Turns: []models.Turn{
			flagTurn(map[string]any{"kind": "outdated", "about": "repository", "subject": "AGENTS.md",
				"what": "AGENTS.md names a test runner the repository does not have."}),
			{ToolCalls: []models.RecordedCall{{Name: "submit_plan", Input: map[string]any{"approach": "Change the operator to +.",
				"files": []any{"add.sh"}, "risks": []any{}, "tests": []any{"Run sh test.sh."}, "not_doing": []any{}}}}},
		}}),
		map[string]forge.Forge{"forgejo": f}, nil)
	enableRepo(t, h, config.RepoEntry{})
	gw := watch(h)
	require.NoError(t, h.engine.HandleForgeEvent(context.Background(), f, &forge.Event{Kind: forge.EventMention, Repo: repo, Actor: "ana",
		Number: issue, Title: "add returns the wrong sum", Text: "@kojo-bot fix this", DeliveryID: "d-1"}))
	h.drain()
	ses := onlySession(t, h)
	require.Equal(t, store.SessionWaiting, ses.Status, ses.Error)

	orch := gw.requests("orchestrator")
	require.NotEmpty(t, orch)
	assert.Contains(t, toolNames(orch[0]), flagTool)
	plan := gw.requests("plan:fix-add")
	require.Len(t, plan, 2)
	assert.Contains(t, toolNames(plan[0]), flagTool, "the planner's read tools do not list it")
	assert.JSONEq(t, flagged, toolResult(plan[1], flagTool))

	flags := flagsOf(t, h, ses.ID)
	require.Len(t, flags, 2)
	bySkill := map[string]store.Flag{}
	for _, fl := range flags {
		bySkill[fl.Skill] = fl
	}
	stepByID := map[string]store.Step{}
	for _, st := range h.steps(ses.ID) {
		stepByID[st.ID] = st
	}

	own, ok := bySkill[""]
	require.True(t, ok, "the orchestrator's flag names no skill")
	st := stepByID[own.StepID]
	assert.Equal(t, store.StepTool, st.Kind)
	assert.Equal(t, flagTool, st.Name)
	assert.Empty(t, st.ParentID, "the orchestrator's own step")
	assert.Equal(t, "memory", own.About)
	assert.Equal(t, "kojo", own.Engine)
	assert.Equal(t, store.KindMention, own.RequestKind)

	planned, ok := bySkill["fix-add"]
	require.True(t, ok, "the planner's flag names the skill it plans")
	st = stepByID[planned.StepID]
	assert.Equal(t, flagTool, st.Name)
	assert.Equal(t, store.StepPlan, stepByID[st.ParentID].Kind, "under the plan's step")

	targets := []string{}
	for _, e := range audits(t, h, "knowledge.flag") {
		targets = append(targets, e.Target)
	}
	assert.ElementsMatch(t, []string{"orchestrator", "fix-add"}, targets)
}

// orchestrate submits a trusted request with no skill on the repository of
// the forge, so the orchestrator answers it, and runs it.
func orchestrate(t *testing.T, h *harness) *store.Session {
	t.Helper()
	ses, err := h.engine.Submit(context.Background(), store.Request{Surface: "cli", Kind: store.KindManual, Repo: repoID,
		Text: "What is wrong with the skills?", Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	h.drain()
	return h.session(ses.ID)
}

// The orchestrator has no skill of its own: its flag about a skill names
// one of the session's skills in subject and is recorded as that skill's,
// in the scope the skill resolves in, where self-improvement reads it for
// that skill and no other.
func TestAnOrchestratorsSkillFlagIsTheNamedSkills(t *testing.T) {
	f, _ := newForge(t)
	ownWhat := "fix-add's instructions do not say to run sh test.sh."
	orgWhat := "triage's instructions name labels the repository does not have."
	h := newHarness(t, recorded(t, models.Recording{Purpose: "orchestrator", Turns: []models.Turn{
		flagTurn(
			map[string]any{"kind": "missing", "about": "skill", "subject": "fix-add", "what": ownWhat},
			map[string]any{"kind": "wrong", "about": "skill", "subject": "triage", "what": orgWhat}),
		{Text: "Noted."},
	}}), map[string]forge.Forge{"forgejo": f}, nil)
	enableRepo(t, h, config.RepoEntry{})
	gw := watch(h)
	ctx := context.Background()
	ses := orchestrate(t, h)

	answers := lastResults(t, gw.requests("orchestrator"))
	require.Len(t, answers, 2)
	for _, a := range answers {
		assert.JSONEq(t, flagged, string(a.Output))
	}
	bySkill := map[string]store.Flag{}
	for _, fl := range flagsOf(t, h, ses.ID) {
		bySkill[fl.Skill] = fl
	}
	require.Len(t, bySkill, 2)
	own, org := store.RepoScope(repoID), store.ScopeOrg
	assert.Equal(t, ownWhat, bySkill["fix-add"].What)
	assert.Equal(t, own, bySkill["fix-add"].Scope, "the repository's own .factory skill")
	assert.Equal(t, orgWhat, bySkill["triage"].What)
	assert.Equal(t, org, bySkill["triage"].Scope, "a built-in skill resolves in the organization")
	for _, fl := range bySkill {
		assert.Equal(t, repoID, fl.Repo)
		assert.Equal(t, store.FlagAboutSkill, fl.About)
		assert.NotEmpty(t, fl.StepID, "the orchestrator's step says who raised it")
	}
	var targets []string
	for _, e := range audits(t, h, "knowledge.flag") {
		targets = append(targets, e.Target)
	}
	assert.ElementsMatch(t, []string{"fix-add", "triage"}, targets)

	read := func(scope, skill string) []string {
		list, err := h.engine.FlagEvidence(ctx, scope, skill, time.Time{})
		require.NoError(t, err)
		var whats []string
		for _, fl := range list {
			whats = append(whats, fl.What)
		}
		return whats
	}
	assert.Equal(t, []string{ownWhat}, read(own, "fix-add"))
	assert.Empty(t, read(own, "triage"))
	assert.Equal(t, []string{orgWhat}, read(org, "triage"))
	assert.Empty(t, read(org, "fix-add"))
}

// An orchestrator's flag about a skill whose subject names none of the
// session's skills, or nothing, records nothing and is answered with what
// to do; it does not count, and a flag that names a skill goes through.
func TestAnOrchestratorsSkillFlagMustNameASkill(t *testing.T) {
	const refused = `{"flagged":false,"note":"nothing was recorded: a flag about a skill names the skill in subject, as you name it to delegate"}`
	f, _ := newForge(t)
	h := newHarness(t, recorded(t, models.Recording{Purpose: "orchestrator", Turns: []models.Turn{
		flagTurn(
			map[string]any{"kind": "wrong", "about": "skill", "subject": "no-such-skill", "what": "The skill is unclear."},
			map[string]any{"kind": "wrong", "about": "skill", "what": "The skill is unclear."}),
		flagTurn(map[string]any{"kind": "wrong", "about": "skill", "subject": "fix-add", "what": "The skill is unclear."}),
		{Text: "Noted."},
	}}), map[string]forge.Forge{"forgejo": f}, nil)
	enableRepo(t, h, config.RepoEntry{})
	gw := watch(h)
	ses := orchestrate(t, h)

	reqs := gw.requests("orchestrator")
	require.Len(t, reqs, 3)
	first := lastResults(t, reqs[:2])
	require.Len(t, first, 2)
	for _, a := range first {
		assert.JSONEq(t, refused, string(a.Output))
	}
	then := lastResults(t, reqs)
	require.Len(t, then, 1)
	assert.JSONEq(t, flagged, string(then[0].Output))

	flags := flagsOf(t, h, ses.ID)
	require.Len(t, flags, 1, "the refused calls recorded nothing")
	assert.Equal(t, "fix-add", flags[0].Skill)
	assert.Len(t, audits(t, h, "knowledge.flag"), 1)
	assert.Len(t, checkpointKeys(t, ses), 1, "only the recorded flag counts towards the session's bound")
}

// Five flags per skill run, twenty per session, and the same flag once. The
// session's keys are in its checkpoint, so a restart keeps the count.
func TestFlagBounds(t *testing.T) {
	enough := `{"flagged":false,"note":"enough flags for this run"}`

	t.Run("five in one run", func(t *testing.T) {
		var calls []map[string]any
		for i := 1; i <= 6; i++ {
			calls = append(calls, aFlag(fmt.Sprintf("Flag number %d of this run.", i)))
		}
		h := newHarness(t, recorded(t, models.Recording{Purpose: "subagent:probe", Turns: []models.Turn{flagTurn(calls...), {Text: "Done."}}}), nil, nil)
		putProbe(h, false, false)
		gw := watch(h)
		id := runProbe(t, h, store.Request{})

		assert.Len(t, flagsOf(t, h, id), 5)
		results := lastResults(t, gw.requests("subagent:probe"))
		require.Len(t, results, 6)
		for _, r := range results[:5] {
			assert.JSONEq(t, flagged, string(r.Output))
		}
		assert.JSONEq(t, enough, string(results[5].Output))
	})

	t.Run("the same flag twice", func(t *testing.T) {
		h := newHarness(t, recorded(t, models.Recording{Purpose: "subagent:probe", Turns: []models.Turn{
			flagTurn(aFlag("The tests run with make test."), aFlag("the  TESTS run with\tMake Test")),
			{Text: "Done."},
		}}), nil, nil)
		putProbe(h, false, false)
		gw := watch(h)
		id := runProbe(t, h, store.Request{})

		flags := flagsOf(t, h, id)
		require.Len(t, flags, 1)
		assert.Equal(t, "The tests run with make test.", flags[0].What)
		results := lastResults(t, gw.requests("subagent:probe"))
		require.Len(t, results, 2)
		assert.JSONEq(t, flagged, string(results[0].Output))
		assert.JSONEq(t, `{"flagged":false,"note":"already flagged in this session"}`, string(results[1].Output))
	})

	t.Run("twenty in a session, across a restart", func(t *testing.T) {
		var delegates []models.RecordedCall
		for i := 1; i <= 5; i++ {
			delegates = append(delegates, models.RecordedCall{Name: "delegate",
				Input: map[string]any{"skill": "probe", "task": fmt.Sprintf("Look it up, round %d.", i)}})
		}
		recs := []models.Recording{{Purpose: "orchestrator", Turns: []models.Turn{
			{ToolCalls: delegates},
			flagTurn(aFlag("The orchestrator's own flag, after the restart.")),
			{Text: "Done."},
		}}}
		for i := 1; i <= 5; i++ {
			var calls []map[string]any
			for j := 1; j <= 5; j++ {
				calls = append(calls, aFlag(fmt.Sprintf("Round %d, flag %d.", i, j)))
			}
			recs = append(recs, models.Recording{Purpose: "subagent:probe", Match: fmt.Sprintf("round %d.", i),
				Turns: []models.Turn{flagTurn(calls...), {Text: "Done."}}})
		}
		h := newHarness(t, recorded(t, recs...), nil, nil)
		putProbe(h, false, false)
		gw := watch(h)
		ctx := context.Background()
		ses, err := h.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Text: "Look it up five times.",
			Actor: store.Actor{ID: "ana", Trusted: true}})
		require.NoError(t, err)

		// The worker stops at the orchestrator's call after the five runs.
		runCtx, stop := context.WithCancel(ctx)
		gw.before = func(_ int, req models.Request) error {
			if req.Purpose == "orchestrator" && len(gw.requests("orchestrator")) == 2 {
				stop()
				return context.Canceled
			}
			return nil
		}
		ran, err := h.engine.RunOne(runCtx)
		require.NoError(t, err)
		require.True(t, ran)
		require.Equal(t, store.SessionQueued, h.session(ses.ID).Status, "the stopped session waits for a worker")
		assert.Len(t, flagsOf(t, h, ses.ID), 20, "five runs of five: the fifth run's are refused")
		sub := gw.requests("subagent:probe")
		require.Len(t, sub, 10)
		for _, r := range lastResults(t, sub) {
			assert.JSONEq(t, enough, string(r.Output), "the fifth run")
		}
		var cp struct {
			FlagKeys []string `json:"flag_keys"`
		}
		require.NoError(t, json.Unmarshal(h.session(ses.ID).Checkpoint, &cp))
		assert.Len(t, cp.FlagKeys, 20, "the checkpoint holds the session's keys")

		// Another worker resumes it from the checkpoint.
		gw.before = nil
		h.drain()
		done := h.session(ses.ID)
		require.Equal(t, store.SessionSucceeded, done.Status, done.Error)
		assert.Len(t, flagsOf(t, h, ses.ID), 20, "the 21st is refused after the restart")
		orch := gw.requests("orchestrator")
		require.Len(t, orch, 4)
		assert.JSONEq(t, enough, toolResult(orch[3], flagTool))
	})
}

// No flag tool where flags are withheld: an untrusted request, a dry run, a
// history eval, a confidential skill or request, and settings/knowledge
// with flags off. A skill that lists the tool gets no more.
func TestNoFlagTool(t *testing.T) {
	ctx := context.Background()
	probeTurns := []models.Turn{flagTurn(aFlag("Nothing says how the tests run.")), {Text: "Done."}}
	probe := func(t *testing.T, listed, confidential bool) (*harness, *watchedModels) {
		h := newHarness(t, recorded(t, models.Recording{Purpose: "subagent:probe", Turns: probeTurns}), nil, nil)
		putProbe(h, listed, confidential)
		return h, watch(h)
	}
	type ran struct {
		h     *harness
		gw    *watchedModels
		id    string
		skill string
	}
	cases := []struct {
		name string
		run  func(t *testing.T, listed bool) ran
	}{
		{"an untrusted request", func(t *testing.T, listed bool) ran {
			h, gw := probe(t, listed, false)
			return ran{h, gw, runProbe(t, h, store.Request{Actor: store.Actor{ID: "eve"}}), "probe"}
		}},
		{"a dry run", func(t *testing.T, listed bool) ran {
			h, gw := probe(t, listed, false)
			return ran{h, gw, runProbe(t, h, store.Request{Kind: store.KindSkillTest, DryRun: true}), "probe"}
		}},
		{"a history eval", func(t *testing.T, listed bool) ran {
			s := newHistSetup(t)
			h := s.harness(t, recorded(t,
				models.Recording{Purpose: "subagent:replay-bug", Turns: []models.Turn{
					{ToolCalls: append(flagTurn(aFlag("Nothing says how calc.sh is tested.")).ToolCalls,
						models.RecordedCall{Name: "set_output", Input: map[string]any{"name": "TEST_CMD", "value": "true"}})},
					{Text: "Done."},
				}},
				models.Recording{Purpose: "judge:replay-bug", Turns: []models.Turn{{JSON: map[string]any{"pass": true, "unmet": []any{}, "feedback": ""}}}}))
			if listed {
				h.putSkill("replay-bug", map[string]string{"SKILL.md": strings.Replace(replaySkill, "comment]", "comment, flag_knowledge]", 1),
					"goals.yaml": replayGoals, "kit.yaml": replayKit})
			}
			gw := watch(h)
			ses, err := h.engine.Submit(ctx, s.request(&store.HistoryRequest{FixPR: 2, FixSHA: s.repo.merge, BaseSHA: s.repo.base, Cutoff: s.cutoff}))
			require.NoError(t, err)
			h.drain()
			return ran{h, gw, ses.ID, "replay-bug"}
		}},
		{"a confidential skill", func(t *testing.T, listed bool) ran {
			h, gw := probe(t, listed, true)
			return ran{h, gw, runProbe(t, h, store.Request{}), "probe"}
		}},
		{"a confidential request", func(t *testing.T, listed bool) ran {
			h, gw := probe(t, listed, false)
			return ran{h, gw, runProbe(t, h, store.Request{Confidential: true}), "probe"}
		}},
		{"flags off", func(t *testing.T, listed bool) ran {
			h, gw := probe(t, listed, false)
			off := false
			_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjKnowledge, config.KnowledgeSettings{Flags: &off}, "test", "")
			require.NoError(t, err)
			return ran{h, gw, runProbe(t, h, store.Request{}), "probe"}
		}},
	}

	// The same session with nothing withheld flags, listed or not.
	for _, listed := range []bool{false, true} {
		t.Run(fmt.Sprintf("nothing withheld, listed %v", listed), func(t *testing.T) {
			h, gw := probe(t, listed, false)
			id := runProbe(t, h, store.Request{})
			reqs := gw.requests("subagent:probe")
			require.Len(t, reqs, 2)
			assert.Equal(t, 1, strings.Count(strings.Join(toolNames(reqs[0]), " "), flagTool), "offered once")
			assert.Len(t, flagsOf(t, h, id), 1)
		})
	}
	for _, listed := range []bool{false, true} {
		for _, c := range cases {
			t.Run(fmt.Sprintf("%s, listed %v", c.name, listed), func(t *testing.T) {
				got := c.run(t, listed)
				reqs := got.gw.requests("subagent:" + got.skill)
				require.Len(t, reqs, 2, "the skill ran")
				for _, r := range reqs {
					assert.NotContains(t, toolNames(r), flagTool)
				}
				assert.Contains(t, toolResult(reqs[1], flagTool), "tool flag_knowledge is not available")
				assert.Empty(t, allFlags(t, got.h))
				assert.Empty(t, audits(t, got.h, "knowledge.flag"))
			})
		}
	}
}

// Once a confidential skill has run, the session is confidential: the
// orchestrator's next model request and a later subagent's carry no flag
// tool, and their calls of it are refused.
func TestNoFlagToolOnceTheSessionIsConfidential(t *testing.T) {
	h := newHarness(t, recorded(t,
		models.Recording{Purpose: "orchestrator", Turns: []models.Turn{
			{ToolCalls: []models.RecordedCall{{Name: "delegate", Input: map[string]any{"skill": "secret", "task": "Look into it."}}}},
			{ToolCalls: append([]models.RecordedCall{{Name: "delegate", Input: map[string]any{"skill": "probe", "task": "Look it up."}}},
				flagTurn(aFlag("Nothing says how the audit runs.")).ToolCalls...)},
			{Text: "Done."},
		}},
		models.Recording{Purpose: "subagent:secret", Turns: []models.Turn{{Text: "Found it."}}},
		models.Recording{Purpose: "subagent:probe", Turns: []models.Turn{flagTurn(aFlag("Nothing says how the tests run.")), {Text: "Done."}}},
	), nil, nil)
	putProbe(h, false, false)
	h.putSkill("secret", map[string]string{"SKILL.md": flagProbe("secret", false, true), "goals.yaml": "max_attempts: 1\n"})
	gw := watch(h)
	ses, err := h.engine.Submit(context.Background(), store.Request{Surface: "cli", Kind: store.KindManual, Text: "Look into it.",
		Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	h.drain()
	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

	orch := gw.requests("orchestrator")
	require.Len(t, orch, 3)
	assert.Contains(t, toolNames(orch[0]), flagTool, "before the confidential skill ran")
	for i, r := range orch[1:] {
		assert.NotContains(t, toolNames(r), flagTool, "orchestrator request %d", i+2)
	}
	assert.Contains(t, toolResult(orch[2], flagTool), "tool flag_knowledge is not available")
	for _, r := range gw.requests("subagent:secret") {
		assert.NotContains(t, toolNames(r), flagTool)
	}
	probe := gw.requests("subagent:probe")
	require.Len(t, probe, 2)
	for _, r := range probe {
		assert.NotContains(t, toolNames(r), flagTool, "a later subagent")
	}
	assert.Contains(t, toolResult(probe[1], flagTool), "tool flag_knowledge is not available")
	assert.Empty(t, allFlags(t, h))
	assert.Empty(t, audits(t, h, "knowledge.flag"))
}

// Alert and red-CI sessions are trusted though nobody attends them: they
// flag, and the flag says what kind of request it came from.
func TestAlertAndRedSessionsMayFlag(t *testing.T) {
	orchestrator := func(t *testing.T, what string) string {
		return recorded(t, models.Recording{Purpose: "orchestrator", Turns: []models.Turn{flagTurn(aFlag(what)), {Text: "Nothing to change."}}})
	}
	t.Run("an alert", func(t *testing.T) {
		h, _, src := alertHarness(t, orchestrator(t, "AGENTS.md does not say where the logs go."), config.AlertSource{}, nil)
		require.NoError(t, h.engine.HandleAlert(context.Background(), src, anAlert("101"), "d-1"))
		h.drain()
		ses := onlySession(t, h)
		flags := flagsOf(t, h, ses.ID)
		require.Len(t, flags, 1)
		assert.Equal(t, store.KindAlert, flags[0].RequestKind)
	})
	t.Run("a red default branch", func(t *testing.T) {
		x := newRedFixture(t, redOn)
		replay(t, x.h, orchestrator(t, "AGENTS.md does not say which check is flaky."))
		require.NoError(t, x.red("main", x.head, "c-1"))
		x.h.drain()
		ses := x.only(t)
		flags := flagsOf(t, x.h, ses.ID)
		require.Len(t, flags, 1)
		assert.Equal(t, store.KindBranchRed, flags[0].RequestKind)
	})
}

// A flag belongs to the scope of what it names. A subject that names a
// memory of another repository, a personal memory or nothing gives the
// session's repository and the same answer as any other flag: a flag never
// says whether a row exists elsewhere. A subagent's flag about a skill is
// its own skill's, in the scope its own skill resolves in, whichever skill
// it names.
func TestFlagScope(t *testing.T) {
	ctx := context.Background()
	f, _ := newForgeWith(t, map[string]string{
		"README.md":                                "Numbers.\n",
		".factory/skills/factory-probe/SKILL.md":   flagProbe("factory-probe", false, false),
		".factory/skills/factory-probe/goals.yaml": "max_attempts: 1\n",
	})
	org, repo := store.ScopeOrg, store.RepoScope(repoID)
	rows := []struct {
		name, skill, repo, about, subject, want string
	}{
		{"a memory of the repository", "probe", repoID, "memory", "mem_repo", repo},
		{"a memory of the organization", "probe", repoID, "memory", "mem_org", org},
		{"a retired memory of the organization", "probe", repoID, "memory", "mem_org_retired", repo},
		{"a memory of another repository", "probe", repoID, "memory", "mem_other", repo},
		{"a personal memory", "probe", repoID, "memory", "mem_personal", repo},
		{"no memory", "probe", repoID, "memory", "mem_none", repo},
		{"a source only the organization notes", "probe", repoID, "source", "linear", org},
		{"a source both note", "probe", repoID, "source", "github", repo},
		{"a source only the repository notes", "probe", repoID, "source", "sentry", repo},
		{"a source nobody notes", "probe", repoID, "source", "jira", repo},
		{"a skill of the repository's .factory", "factory-probe", repoID, "skill", "factory-probe", repo},
		{"a skill of the organization", "probe", repoID, "skill", "probe", org},
		{"another skill, from a skill of the repository's .factory", "factory-probe", repoID, "skill", "probe", repo},
		{"a skill of the repository's .factory, from a skill of the organization", "probe", repoID, "skill", "factory-probe", org},
		{"a file of the repository", "probe", repoID, "repository", "AGENTS.md", repo},
		{"something else", "probe", repoID, "other", "", repo},
		{"a session without a repository", "probe", "", "repository", "AGENTS.md", org},
		{"a session without a repository, a memory of one", "probe", "", "memory", "mem_repo", org},
	}
	var recs []models.Recording
	for i, r := range rows {
		in := map[string]any{"kind": "wrong", "about": r.about, "what": "Row: " + r.name}
		if r.subject != "" {
			in["subject"] = r.subject
		}
		recs = append(recs, models.Recording{Purpose: "subagent:" + r.skill, Match: fmt.Sprintf("[row %d]", i),
			Turns: []models.Turn{flagTurn(in), {Text: "Done."}}})
	}
	h := newHarness(t, recorded(t, recs...), map[string]forge.Forge{"forgejo": f}, nil)
	enableRepo(t, h, config.RepoEntry{})
	putProbe(h, false, false)
	for _, m := range []store.Memory{
		{ID: "mem_repo", Repo: repoID, Topic: "tests", Content: "The tests run with sh test.sh."},
		{ID: "mem_org", Topic: "style", Content: "Shell scripts are POSIX sh."},
		{ID: "mem_org_retired", Topic: "style", Content: "Shell scripts are bash.", RetiredAt: time.Now()},
		{ID: "mem_other", Repo: "forgejo/acme/other", Topic: "tests", Content: "The other tests run with npm test."},
		{ID: "mem_personal", Person: "email:ana@acme.test", Topic: "answers", Content: "Ana likes short answers."},
		{Kind: store.MemorySource, Server: "linear", Content: "Issues are in team ADD."},
		{Kind: store.MemorySource, Server: "github", Content: "Releases are tagged vX.Y.Z."},
		{Kind: store.MemorySource, Server: "github", Repo: repoID, Content: "The adder's releases are tagged adder-vX.Y.Z."},
		{Kind: store.MemorySource, Server: "sentry", Repo: repoID, Content: "The adder's errors are in project adder."},
	} {
		require.NoError(t, h.store.AddMemory(ctx, &m))
	}
	gw := watch(h)

	answers := map[string]string{}
	for i, r := range rows {
		id := runProbe(t, h, store.Request{Repo: r.repo, Skill: r.skill, Text: fmt.Sprintf("[row %d] What is wrong?", i)})
		flags := flagsOf(t, h, id)
		require.Len(t, flags, 1, r.name)
		assert.Equal(t, r.want, flags[0].Scope, r.name)
		assert.Equal(t, r.repo, flags[0].Repo, r.name)
		assert.Equal(t, r.skill, flags[0].Skill, "%s: a subagent's flag is its own skill's, whatever it names", r.name)
		reqs := gw.requests("subagent:" + r.skill)
		answers[r.name] = toolResult(reqs[len(reqs)-1], flagTool)
	}
	for _, name := range []string{"a memory of another repository", "a personal memory", "no memory", "a retired memory of the organization"} {
		assert.Equal(t, answers["a memory of the repository"], answers[name], "%s is answered as any flag", name)
	}
	assert.JSONEq(t, flagged, answers["no memory"])
}

// Each argument is checked: an argument over its limit is refused, naming
// it and the limit, and records nothing. Limits count characters, not
// bytes; a subject is made one line.
func TestFlagArguments(t *testing.T) {
	wide := strings.Repeat("é", 600)
	calls := []map[string]any{
		{"kind": "wrong", "about": "repository", "what": strings.Repeat("a", 601)},
		{"kind": "wrong", "about": "repository", "subject": "wide", "what": wide},
		{"kind": "missing", "about": "repository", "subject": "lib/\nmean.sh\u0007 x", "what": "No test covers lib/mean.sh."},
		{"kind": "maybe", "about": "repository", "what": "x"},
		{"kind": "wrong", "about": "everything", "what": "x"},
		{"kind": "wrong", "about": "repository", "what": "  "},
		{"kind": "wrong", "about": "repository", "subject": strings.Repeat("s", 201), "what": "x"},
		{"kind": "wrong", "about": "repository", "what": "x", "correction": strings.Repeat("c", 1001)},
		{"kind": "wrong", "about": "repository", "what": "x", "how_known": strings.Repeat("h", 301)},
	}
	h := newHarness(t, recorded(t, models.Recording{Purpose: "subagent:probe", Turns: []models.Turn{flagTurn(calls...), {Text: "Done."}}}), nil, nil)
	putProbe(h, false, false)
	gw := watch(h)
	id := runProbe(t, h, store.Request{})

	results := lastResults(t, gw.requests("subagent:probe"))
	require.Len(t, results, len(calls))
	errorOf := func(i int) string {
		var out struct {
			Error string `json:"error"`
		}
		require.NoError(t, json.Unmarshal(results[i].Output, &out))
		require.NotEmpty(t, out.Error, "call %d is refused", i)
		return out.Error
	}
	for i, words := range map[int][]string{
		0: {"what", "600"}, 3: {"kind", "missing", "wrong", "outdated"}, 4: {"about", "skill", "memory", "repository", "source", "other"},
		5: {"what"}, 6: {"subject", "200"}, 7: {"correction", "1000"}, 8: {"how_known", "300"},
	} {
		msg := errorOf(i)
		for _, w := range words {
			assert.Contains(t, msg, w, "call %d", i)
		}
	}
	assert.JSONEq(t, flagged, string(results[1].Output), "600 characters of two bytes each")
	assert.JSONEq(t, flagged, string(results[2].Output))

	flags := flagsOf(t, h, id)
	require.Len(t, flags, 2, "only the two accepted are recorded")
	bySubject := map[string]store.Flag{}
	for _, fl := range flags {
		bySubject[fl.Subject] = fl
	}
	assert.Equal(t, wide, bySubject["wide"].What)
	_, ok := bySubject["lib/ mean.sh x"]
	assert.True(t, ok, "the subject is one line: %v", flags)
	assert.Len(t, audits(t, h, "knowledge.flag"), 2)
}
