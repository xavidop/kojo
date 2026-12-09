package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/eval"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/chat"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	builtin "github.com/xavidop/kojo/skills"
)

// The line a proposal adds to fix-add's instructions in these tests.
const runTheTest = "Run sh test.sh and read its output before you finish."

var improvedSkill = fixAddSkill + runTheTest + "\n"

// improveAnswer is a recorded answer of the proposing call.
func improveAnswer(match, skillMD, goalsYAML string) string {
	b, _ := json.Marshal(map[string]any{
		"propose": true, "summary": "Tell the agent to run the test before it finishes.",
		"skill_md": skillMD, "goals_yaml": goalsYAML, "reason": "",
		"changes": []map[string]any{
			{"change": "Add an instruction to run the test and read its output.", "evidence": []string{"E1", "e2", "E99"}},
			{"change": "Nothing else changes.", "evidence": []string{}},
		},
	})
	rec := "\n- purpose: improve\n"
	if match != "" {
		rec += "  match: " + fmt.Sprintf("%q", match) + "\n"
	}
	return rec + "  turns:\n    - json: " + string(b) + "\n"
}

// fakeEvals finishes an eval at once, with the pass rate the test gives the
// draft it is asked to evaluate.
type fakeEvals struct {
	st         store.Store
	noFixtures bool
	rate       func(d *store.SkillDraft) float64
	started    []string // the authors of the drafts evaluated
	// cfg, when set, gives each case a session that pinned the revisions
	// an eval of the draft reads now, as eval.Runner's sessions do.
	cfg *config.Manager
}

func (f *fakeEvals) HasFixtures(string) bool { return !f.noFixtures }

func (f *fakeEvals) Start(ctx context.Context, skill, draftID, author string) (string, error) {
	d, err := f.st.GetDraft(ctx, draftID)
	if err != nil {
		return "", err
	}
	f.started = append(f.started, d.Author)
	rate := f.rate(d)
	run := &store.EvalRun{Skill: skill, DraftID: draftID, Author: author, Status: "done", PassRate: rate,
		Cases: []store.EvalCase{{Name: "adder", Passed: rate >= 1, Attempts: 1}, {Name: "subtractor", Passed: rate > 0, Attempts: 1}}}
	if f.cfg != nil {
		for i := range run.Cases {
			ses, err := f.st.Enqueue(ctx, store.Request{Surface: "eval", Kind: store.KindEval, Skill: skill, DraftID: draftID, DryRun: true,
				Text: run.Cases[i].Name, Actor: store.Actor{ID: author, Trusted: true}})
			if err != nil {
				return "", err
			}
			// What run.load pins for the eval of a draft.
			snap := f.cfg.Snapshot("")
			if repo, ok := strings.CutPrefix(d.Scope, "repo:"); ok {
				f.cfg.AgentsFor(ctx, snap, repo, nil)
			}
			ses.Status, ses.Revisions = store.SessionSucceeded, snap.Revisions
			if err := f.st.UpdateSession(ctx, ses); err != nil {
				return "", err
			}
			run.Cases[i].SessionID = ses.ID
		}
	}
	if err := f.st.PutEvalRun(ctx, run); err != nil {
		return "", err
	}
	return run.ID, nil
}

// rates gives the copy of the version in use one pass rate and the proposal
// another.
func rates(inUse, proposal float64) func(*store.SkillDraft) float64 {
	return func(d *store.SkillDraft) float64 {
		if d.Author == core.BaselineAuthor {
			return inUse
		}
		return proposal
	}
}

// improveHarness is a factory whose org has the dashboard-managed skill
// fix-add, self-improvement turned on for it, and evals that finish at once.
func improveHarness(t *testing.T, recordings string, evalRate func(*store.SkillDraft) float64) (*harness, *fakeEvals, *fakeChat) {
	t.Helper()
	return improveHarnessOn(t, recordings, evalRate, nil)
}

// improveHarnessOn is improveHarness with forges.
func improveHarnessOn(t *testing.T, recordings string, evalRate func(*store.SkillDraft) float64, forges map[string]forge.Forge) (*harness, *fakeEvals, *fakeChat) {
	t.Helper()
	slack := &fakeChat{}
	h := newHarness(t, recordings, forges, map[string]chat.Adapter{"slack": slack})
	h.putSkill("fix-add", map[string]string{"SKILL.md": fixAddSkill, "goals.yaml": fixAddGoals, "kit.yaml": "resources: { cpu: \"1\" }\n"})
	evals := &fakeEvals{st: h.store, rate: evalRate}
	h.engine.Evals = evals
	h.improvement(store.ScopeOrg, config.ImprovementSettings{Enabled: true, Skills: []string{"fix-add"}, Notify: "C42"})
	return h, evals, slack
}

func (h *harness) improvement(scope string, s config.ImprovementSettings) {
	h.t.Helper()
	_, err := h.cfg.Put(context.Background(), scope, config.ObjImprovement, s, "admin@acme.test", "")
	require.NoError(h.t, err)
}

// rejectedRun records a real session in which the goal critic rejected the
// result of the org's fix-add, the way a session records it: a critic step
// with the verdict, and a skill.run audit entry.
func (h *harness) rejectedRun(failure, output string) string {
	h.t.Helper()
	return h.rejectedRunOn("", failure, output)
}

// rejectedRunOn is rejectedRun for a session of a repository.
func (h *harness) rejectedRunOn(repo, failure, output string) string {
	h.t.Helper()
	ctx := context.Background()
	ses, err := h.store.Enqueue(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Repo: repo, Text: "the adder is wrong",
		Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(h.t, err)
	rev, ok := h.cfg.Active(store.ScopeOrg, config.ObjSkillPrefix+"fix-add")
	require.True(h.t, ok)
	ses.Status, ses.SkillSHAs = store.SessionFailed, map[string]string{"fix-add": rev.ID}
	require.NoError(h.t, h.store.UpdateSession(ctx, ses))
	in, _ := json.Marshal(map[string]any{"skill": "fix-add"})
	out, _ := json.Marshal(map[string]any{"passed": false, "failures": []string{failure},
		"checks": []map[string]any{{"name": "tests pass", "passed": false, "exit_code": 1, "output": output}}})
	require.NoError(h.t, h.store.AppendStep(ctx, &store.Step{SessionID: ses.ID, Kind: store.StepCritic, Name: "goal critic", Status: "ok",
		Input: in, Output: out, StartedAt: time.Now().UTC()}))
	detail, _ := json.Marshal(map[string]any{"passed": false, "attempts": 3})
	require.NoError(h.t, h.store.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "skill.run", Target: "fix-add", Detail: detail}))
	return ses.ID
}

func (h *harness) rejectedRuns(n int) []string {
	var ids []string
	for i := 0; i < n; i++ {
		ids = append(ids, h.rejectedRun(`check "tests pass" failed (exit 1)`, "expected 5, got 6"))
	}
	return ids
}

func (h *harness) proposals(scope string) []store.Proposal {
	h.t.Helper()
	list, err := h.store.ListProposals(context.Background(), store.ProposalFilter{Scope: scope, Skill: "fix-add"})
	require.NoError(h.t, err)
	return list
}

func (h *harness) draftsOf(p store.Proposal) []store.SkillDraft {
	h.t.Helper()
	all, err := h.store.ListDrafts(context.Background(), p.Scope)
	require.NoError(h.t, err)
	var out []store.SkillDraft
	for _, d := range all {
		if d.ProposalID == p.ID {
			out = append(out, d)
		}
	}
	return out
}

func (h *harness) auditActions(prefix string) map[string]int {
	h.t.Helper()
	entries, err := h.store.ListAudit(context.Background(), store.AuditFilter{Action: prefix})
	require.NoError(h.t, err)
	out := map[string]int{}
	for _, e := range entries {
		out[e.Action]++
	}
	return out
}

// counterSum adds up every series of a counter whose labels include labels.
func counterSum(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	total := 0.0
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
	metric:
		for _, m := range f.GetMetric() {
			got := map[string]string{}
			for _, l := range m.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}
			for k, v := range labels {
				if got[k] != v {
					continue metric
				}
			}
			total += m.GetCounter().GetValue()
		}
	}
	return total
}

// The whole loop on real work: three sessions on a repository whose results
// the goal critic rejects, a lesson from a review and a pull request closed
// unmerged are the evidence; the periodic check queues a proposal for the
// repository's own skill; it is measured by the real eval runner against the
// version in use, does better, and is left for a person, with nothing
// activated.
func TestEvidenceBecomesAMeasuredProposalForAPerson(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed: the self-improvement loop on real sessions did not run")
	}
	// The subagent gets the adder wrong unless its instructions tell it to
	// run the test: the recording with a match is the improved skill's.
	recordings := `
- purpose: orchestrator
  turns:
    - text: "Delegating the fix."
      tool_calls:
        - { name: delegate, input: { skill: fix-add, task: "Fix add.sh so that sh test.sh passes." } }
    - text: "The fix did not pass the checks."
- purpose: subagent:fix-add
  repeat_last: true
  turns:
    - tool_calls:
        - { name: edit_file, input: { path: add.sh, old_string: "$1 - $2", new_string: "$1 * $2" } }
        - { name: set_output, input: { name: TEST_CMD, value: "sh test.sh" } }
    - text: "Done."
- purpose: subagent:fix-add
  match: "` + runTheTest + `"
  turns:
    - tool_calls:
        - { name: edit_file, input: { path: add.sh, old_string: "$1 - $2", new_string: "$1 + $2" } }
        - { name: set_output, input: { name: TEST_CMD, value: "sh test.sh" } }
    - tool_calls:
        - { name: exec, input: { command: "sh test.sh && echo ok" } }
    - text: "The adder subtracted; it now adds, and the test passes."
- purpose: judge:fix-add
  turns:
    - json: { pass: true, unmet: [], feedback: "" }
` + improveAnswer("", improvedSkill, "")

	f, repo := newForge(t)
	slack := &fakeChat{}
	h := newHarness(t, recordings, map[string]forge.Forge{"forgejo": f}, map[string]chat.Adapter{"slack": slack})
	reg := prometheus.NewRegistry()
	h.engine.Metrics = core.NewMetrics(reg)
	enableRepo(t, h, config.RepoEntry{})
	ctx := context.Background()
	scope := store.RepoScope(repoID)

	fixtures := fstest.MapFS{
		"fixtures/fix-add/adder/case.yaml":    {Data: []byte("task: add.sh returns the wrong sum\n")},
		"fixtures/fix-add/adder/repo/add.sh":  adderFixture["add.sh"],
		"fixtures/fix-add/adder/repo/test.sh": adderFixture["test.sh"],
	}
	h.engine.Fixtures = eval.Fixture(fixtures)
	h.engine.Evals = &eval.Runner{Engine: h.engine, Store: h.store, FS: fixtures, CaseTimeout: time.Minute}
	t.Cleanup(core.SetImprovePoll(20 * time.Millisecond))

	// Off by default: nothing is proposed, by the check or by hand.
	n, err := h.engine.ImproveTick(ctx, time.Now())
	require.NoError(t, err)
	assert.Zero(t, n)
	_, _, err = h.engine.StartImprovement(ctx, scope, "fix-add", "dashboard", store.Actor{ID: "ana@acme.test"})
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "not turned on")
	h.improvement(scope, config.ImprovementSettings{Enabled: true, Notify: "C42"})

	// Three real sessions whose results the goal critic rejects.
	var worked []string
	for i := 1; i <= 3; i++ {
		issue := f.AddIssue(repo, forge.Issue{Title: "add returns the wrong sum", Body: "2 + 3 gives -1", Author: "ana"})
		require.NoError(t, h.engine.HandleForgeEvent(ctx, f, &forge.Event{Kind: forge.EventMention, Repo: repo, Actor: "ana", Number: issue,
			Title: "add returns the wrong sum", Text: "@kojo-bot fix this", DeliveryID: fmt.Sprintf("d-%d", i)}))
		h.drain()
		if i == 1 {
			// One rejected result is not a pattern.
			n, err := h.engine.ImproveTick(ctx, time.Now())
			require.NoError(t, err)
			assert.Zero(t, n, "one data point proposes nothing")
			_, _, err = h.engine.StartImprovement(ctx, scope, "fix-add", "dashboard", store.Actor{ID: "ana@acme.test"})
			require.ErrorIs(t, err, core.ErrRejected)
			assert.Contains(t, err.Error(), "not enough evidence")
			assert.Empty(t, h.proposals(scope))
		}
	}
	for _, s := range sessionsOf(t, h, store.KindMention) {
		require.Equal(t, store.SessionFailed, s.Status, "the critic rejected the work")
		worked = append(worked, s.ID)
	}
	require.Len(t, worked, 3)
	// A maintainer taught a lesson in a review, and closed one pull request.
	prs, err := h.store.ListPullRequests(ctx, store.PullRequestFilter{Repo: repoID})
	require.NoError(t, err)
	require.Len(t, prs, 3)
	lesson := &store.Memory{Repo: repoID, Kind: store.MemoryLesson, Skill: "fix-add", Topic: "testing", Source: store.ReviewSource(prs[0].Number, "ana"),
		URL: "https://forge.test/acme/adder/pulls/1#c9", Content: "Always run the test script before opening a pull request."}
	require.NoError(t, h.store.AddMemory(ctx, lesson))
	closed := prs[0]
	closed.State, closed.ClosedAt = store.PRClosed, time.Now().UTC()
	require.NoError(t, h.store.UpdatePullRequest(ctx, &closed))

	n, err = h.engine.ImproveTick(ctx, time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, n, "enough evidence queues one proposal")
	// One at a time: while it is open nothing else is queued for the skill.
	n, err = h.engine.ImproveTick(ctx, time.Now())
	require.NoError(t, err)
	assert.Zero(t, n)
	_, _, err = h.engine.StartImprovement(ctx, scope, "fix-add", "dashboard", store.Actor{ID: "ana@acme.test"})
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "already has an open proposal")

	// Run the queue until the proposal is measured: its own session, and
	// the eval sessions of the proposal and of the version in use.
	deadline := time.Now().Add(90 * time.Second)
	for {
		ran, err := h.engine.RunOne(ctx)
		require.NoError(t, err)
		list := h.proposals(scope)
		require.Len(t, list, 1)
		if list[0].Status != store.ProposalProposing && list[0].Status != store.ProposalEvaluating {
			break
		}
		require.True(t, time.Now().Before(deadline), "the proposal was not measured in time (status %s)", list[0].Status)
		if !ran {
			time.Sleep(10 * time.Millisecond)
		}
	}
	h.drain()

	p := h.proposals(scope)[0]
	require.Equal(t, store.ProposalReady, p.Status, p.Note)
	assert.Equal(t, core.TriggerSchedule, p.Trigger)
	assert.True(t, p.Measured)
	assert.InDelta(t, 1.0, p.PassRate, 1e-9, "the proposed skill fixes the fixture")
	assert.InDelta(t, 0.0, p.BaselinePassRate, 1e-9, "the version in use does not")
	assert.Contains(t, p.Note, "passed 100% of the eval cases; the version in use passes 0%")
	assert.Equal(t, "Tell the agent to run the test before it finishes.", p.Summary)
	assert.Empty(t, p.Loosens)
	assert.Empty(t, p.Refused)
	assert.Contains(t, p.Files["SKILL.md"], runTheTest)
	assert.Equal(t, repoFiles[".factory/skills/fix-add/kit.yaml"], p.Files["kit.yaml"], "the kit is the one in use")
	assert.NotContains(t, p.BaseFiles["SKILL.md"], runTheTest)

	// The evidence names what to look up: the three sessions, the lesson
	// and the pull request. The rationale cites it; a reference the model
	// made up is dropped.
	require.Len(t, p.Evidence, 5)
	var sessions []string
	for _, e := range p.Evidence[:3] {
		assert.Equal(t, store.EvidenceCritic, e.Kind)
		assert.Contains(t, e.Text, `check "tests pass" failed`)
		sessions = append(sessions, e.SessionID)
	}
	assert.ElementsMatch(t, worked, sessions)
	assert.Equal(t, store.EvidenceLesson, p.Evidence[3].Kind)
	assert.Equal(t, lesson.ID, p.Evidence[3].MemoryID)
	assert.Equal(t, prs[0].Number, p.Evidence[3].Number)
	assert.Equal(t, lesson.URL, p.Evidence[3].URL)
	assert.Equal(t, store.EvidencePullRequest, p.Evidence[4].Kind)
	assert.Equal(t, closed.Number, p.Evidence[4].Number)
	assert.Contains(t, p.Evidence[4].Text, "closed without merging")
	require.Len(t, p.Rationale, 2)
	assert.Equal(t, []string{"E1", "E2"}, p.Rationale[0].Evidence)
	assert.Empty(t, p.Rationale[1].Evidence)

	// It is a draft whose author is kōjō, with its eval attached. The copy
	// of the version in use that was measured is gone.
	drafts := h.draftsOf(p)
	require.Len(t, drafts, 1)
	d := drafts[0]
	assert.Equal(t, p.DraftID, d.ID)
	assert.Equal(t, store.ProposalAuthor, d.Author)
	assert.Equal(t, p.EvalRunID, d.EvalRunID)
	assert.Contains(t, d.Files["SKILL.md"], runTheTest)
	mine, err := h.store.GetEvalRun(ctx, p.EvalRunID)
	require.NoError(t, err)
	base, err := h.store.GetEvalRun(ctx, p.BaselineRunID)
	require.NoError(t, err)
	require.Len(t, mine.Cases, 1)
	assert.True(t, mine.Cases[0].Passed)
	assert.False(t, base.Cases[0].Passed)

	// Nothing was activated: the repository still resolves the skill it had.
	set, err := h.engine.Skills.Resolve(ctx, repoID, h.cfg.Snapshot(repoID))
	require.NoError(t, err)
	assert.NotContains(t, set.Skills["fix-add"].Instructions, runTheTest)
	assert.Equal(t, skills.LayerRepo, set.Skills["fix-add"].Layer)
	_, dashboardManaged := h.cfg.Active(scope, config.ObjSkillPrefix+"fix-add")
	assert.False(t, dashboardManaged)
	assert.Zero(t, h.auditActions("skill.activate")["skill.activate"])
	assert.Empty(t, calls(f, "MergePR"))

	// The maintainers are told where to review it.
	slack.mu.Lock()
	posts := append([]string{}, slack.posts...)
	slack.mu.Unlock()
	require.Len(t, posts, 1)
	assert.Contains(t, posts[0], "kōjō proposes a change to the skill fix-add")
	assert.Contains(t, posts[0], "https://kojo.test/skills/proposals/"+p.ID)

	ses := h.session(p.SessionID)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	assert.Equal(t, store.KindImprove, ses.Trigger)
	assert.Equal(t, "proposal_ready", ses.Result.Outcome)
	assert.Contains(t, ses.Result.Summary, "A person approves or rejects it")
	assert.Positive(t, ses.CostUSD, "the proposing call is priced into the session")
	var modelCalls int
	for _, st := range h.steps(ses.ID) {
		if st.Kind == store.StepModel {
			modelCalls++
			assert.Equal(t, core.ImprovePurpose, st.Name)
		}
	}
	assert.Equal(t, 1, modelCalls, "one model call writes the proposal")

	actions := h.auditActions("skill.proposal.")
	assert.Equal(t, map[string]int{"skill.proposal.start": 1, "skill.proposal.create": 1, "skill.proposal.validate": 1}, actions)
	assert.InDelta(t, 1, counterSum(t, reg, "kojo_skill_proposals_total", map[string]string{"scope": scope, "skill": "fix-add", "trigger": "schedule"}), 1e-9)
	assert.InDelta(t, 1, counterSum(t, reg, "kojo_skill_proposal_outcomes_total", map[string]string{"skill": "fix-add", "outcome": "ready"}), 1e-9)

	// A person approves it elsewhere (the dashboard activates the draft and
	// then records it). Evidence from before the approval was about the
	// version it replaced, so the next proposal starts from nothing.
	approved, err := h.engine.ProposalApproved(ctx, p.ID, "bo@acme.test", map[string]any{"via": "git"})
	require.NoError(t, err)
	assert.Equal(t, store.ProposalApproved, approved.Status)
	assert.Equal(t, "bo@acme.test", approved.DecidedBy)
	assert.Empty(t, h.draftsOf(p))
	n, err = h.engine.ImproveTick(ctx, time.Now().Add(30*24*time.Hour-time.Hour))
	require.NoError(t, err)
	assert.Zero(t, n, "after the cooldown the old evidence does not count again")
	assert.InDelta(t, 1, counterSum(t, reg, "kojo_skill_proposal_outcomes_total", map[string]string{"outcome": "approved"}), 1e-9)
}

func TestProposalThatWidensTheSkillIsRefused(t *testing.T) {
	cases := map[string]struct {
		skillMD, goals string
		want           string
	}{
		"a tool": {skillMD: strings.Replace(improvedSkill, "exec, git_diff, set_output]", "exec, git_diff, set_output, comment]", 1),
			want: "the tool comment is added"},
		"a kit of its own": {skillMD: strings.Replace(improvedSkill, "outputs: [TEST_CMD]", "outputs: [TEST_CMD]\nkit: ./open.yaml", 1),
			want: "it does not validate: kit ./open.yaml named in SKILL.md is missing"},
		"another name": {skillMD: strings.Replace(improvedSkill, "name: fix-add", "name: fix-all", 1), want: "renamed from fix-add to fix-all"},
		"an unknown tier": {skillMD: strings.Replace(improvedSkill, "model_tier: strong", "model_tier: huge", 1),
			want: "the model tier changes from strong to huge"},
		"a broken file":       {skillMD: improvedSkill, goals: "checks: [", want: "it does not validate: goals.yaml"},
		"a judge on any tier": {skillMD: improvedSkill, goals: strings.Replace(fixAddGoals, "judge:\n", "judge:\n  model_tier: huge\n", 1), want: "the judge's model tier"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h, evals, slack := improveHarness(t, improveAnswer("", c.skillMD, c.goals), rates(0.5, 1))
			ctx := context.Background()
			h.rejectedRuns(3)
			p, ses, err := h.engine.StartImprovement(ctx, store.ScopeOrg, "fix-add", "dashboard", store.Actor{ID: "ana@acme.test"})
			require.NoError(t, err)
			assert.Equal(t, store.ProposalProposing, p.Status)
			h.drain()

			got := h.proposals(store.ScopeOrg)[0]
			require.Equal(t, store.ProposalRefused, got.Status, got.Note)
			assert.Contains(t, strings.Join(got.Refused, "\n"), c.want)
			assert.Contains(t, got.Note, "The proposal was refused")
			assert.NotEmpty(t, got.Files, "what was proposed is kept for the record")
			assert.False(t, got.ClosedAt.IsZero())
			assert.Empty(t, h.draftsOf(got), "a refused proposal never becomes a draft")
			assert.Empty(t, evals.started, "and is never evaluated")
			assert.Empty(t, slack.posts, "nor announced")
			assert.Equal(t, store.SessionSucceeded, h.session(ses.ID).Status, "the session did its work: it refused")
			assert.Equal(t, "proposal_closed", h.session(ses.ID).Result.Outcome)

			actions := h.auditActions("skill.proposal.")
			assert.Equal(t, 1, actions["skill.proposal.close"])
			entries, err := h.store.ListAudit(ctx, store.AuditFilter{Action: "skill.proposal.close"})
			require.NoError(t, err)
			assert.Contains(t, string(entries[0].Detail), `"status":"refused"`)
			assert.Equal(t, "org/fix-add", entries[0].Target)
			rev, _ := h.cfg.Active(store.ScopeOrg, config.ObjSkillPrefix+"fix-add")
			assert.Equal(t, "test", rev.Author, "the skill in use is untouched")
		})
	}
}

func TestProposalMustCiteItsEvidence(t *testing.T) {
	answer, _ := json.Marshal(map[string]any{"propose": true, "summary": "Work harder.", "skill_md": improvedSkill, "reason": "",
		"changes": []map[string]any{{"change": "Because I say so.", "evidence": []string{"E77", "the lesson"}}}})
	h, evals, _ := improveHarness(t, "\n- purpose: improve\n  turns:\n    - json: "+string(answer)+"\n", rates(0.5, 1))
	h.rejectedRuns(3)
	_, _, err := h.engine.StartImprovement(context.Background(), store.ScopeOrg, "fix-add", "cli", store.Actor{ID: "token:ana"})
	require.NoError(t, err)
	h.drain()
	got := h.proposals(store.ScopeOrg)[0]
	require.Equal(t, store.ProposalRefused, got.Status)
	assert.Equal(t, []string{"it cites none of the evidence it was given"}, got.Refused)
	assert.Empty(t, evals.started)
}

func TestLoosenedGoalsAreListedForTheApprover(t *testing.T) {
	looser := `max_attempts: 5
checks:
  - name: tests pass
    run: ${TEST_CMD}
    skip_if_unset: true
constraints:
  max_changed_lines: 50
`
	h, evals, slack := improveHarness(t, improveAnswer("", improvedSkill, looser), rates(1, 1))
	ids := h.rejectedRuns(3)
	p, _, err := h.engine.StartImprovement(context.Background(), store.ScopeOrg, "fix-add", "mcp", store.Actor{ID: "token:ana"})
	require.NoError(t, err)
	h.drain()

	got := h.proposals(store.ScopeOrg)[0]
	require.Equal(t, store.ProposalReady, got.Status, got.Note)
	assert.Equal(t, p.ID, got.ID)
	assert.Equal(t, core.TriggerManual, got.Trigger)
	assert.Equal(t, "token:ana", got.RequestedBy)
	assert.ElementsMatch(t, []string{
		"max_attempts raised from 3 to 5",
		`the check "tests pass" gains skip_if_unset: it is skipped when its value was not recorded`,
		"max_changed_lines raised from 10 to 50",
		"the forbidden path test.sh is removed",
		"the judge and its rubric are removed",
	}, got.Loosens)
	assert.Equal(t, []string{store.ProposalAuthor, core.BaselineAuthor}, evals.started, "the proposal and the version in use are both evaluated")
	require.Len(t, got.Evidence, 3)
	assert.ElementsMatch(t, ids, []string{got.Evidence[0].SessionID, got.Evidence[1].SessionID, got.Evidence[2].SessionID})
	require.Len(t, slack.posts, 1)
	assert.Contains(t, slack.posts[0], "It loosens the bar in 5 way(s)")
	assert.Contains(t, h.session(got.SessionID).Result.Summary, "max_attempts raised from 3 to 5")
	drafts := h.draftsOf(got)
	require.Len(t, drafts, 1, "the copy of the version in use is removed once it is measured")
	assert.Equal(t, looser, drafts[0].Files["goals.yaml"])
}

func TestProposalThatDoesWorseIsClosedWithTheNumbers(t *testing.T) {
	cases := map[string]struct {
		inUse, proposal, min float64
		ready                bool
		want                 string
	}{
		"worse than the version in use": {inUse: 1, proposal: 0.5, want: "the proposal passed 50% of the eval cases and the version in use passes 100%"},
		"below the activation minimum": {inUse: 0.5, proposal: 0.5, min: 0.7,
			want: "the proposal passed 50% of the eval cases, below the activation policy's minimum of 70% (the version in use passes 50%)"},
		"as good as the version in use": {inUse: 0.5, proposal: 0.5, min: 0.5, ready: true},
		"better":                        {inUse: 0, proposal: 0.5, ready: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h, _, slack := improveHarness(t, improveAnswer("", improvedSkill, ""), rates(c.inUse, c.proposal))
			reg := prometheus.NewRegistry()
			h.engine.Metrics = core.NewMetrics(reg)
			ctx := context.Background()
			// A minimum of 0 is the seeded policy: putting it again changes
			// nothing.
			if _, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjActivation, config.ActivationPolicy{MinEvalPassRate: c.min}, "admin", ""); err != nil {
				require.ErrorIs(t, err, config.ErrUnchanged)
			}
			h.rejectedRuns(3)
			_, _, err := h.engine.StartImprovement(ctx, store.ScopeOrg, "fix-add", "dashboard", store.Actor{ID: "ana@acme.test"})
			require.NoError(t, err)
			h.drain()

			got := h.proposals(store.ScopeOrg)[0]
			assert.InDelta(t, c.proposal, got.PassRate, 1e-9)
			assert.InDelta(t, c.inUse, got.BaselinePassRate, 1e-9)
			validated, err := h.store.ListAudit(ctx, store.AuditFilter{Action: "skill.proposal.validate"})
			require.NoError(t, err)
			require.Len(t, validated, 1, "the validation result is audited either way")
			if c.ready {
				require.Equal(t, store.ProposalReady, got.Status, got.Note)
				assert.Contains(t, string(validated[0].Detail), `"outcome":"ready"`)
				assert.Len(t, slack.posts, 1)
				return
			}
			require.Equal(t, store.ProposalDidNotHoldUp, got.Status)
			assert.Contains(t, got.Note, "It did not hold up: "+c.want)
			assert.Contains(t, string(validated[0].Detail), `"outcome":"did_not_hold_up"`)
			assert.Empty(t, h.draftsOf(got), "its draft is removed")
			assert.Empty(t, got.DraftID)
			assert.Empty(t, slack.posts, "it is never announced as ready")
			assert.Zero(t, counterSum(t, reg, "kojo_skill_proposal_outcomes_total", map[string]string{"outcome": "ready"}))
			assert.InDelta(t, 1, counterSum(t, reg, "kojo_skill_proposal_outcomes_total", map[string]string{"outcome": "did_not_hold_up"}), 1e-9)
			assert.Contains(t, got.Files["SKILL.md"], runTheTest, "what was proposed can still be read")
			assert.Equal(t, "proposal_closed", h.session(got.SessionID).Result.Outcome)
		})
	}
}

func TestSkillWithoutFixturesIsLeftUnmeasured(t *testing.T) {
	h, evals, _ := improveHarness(t, improveAnswer("", improvedSkill, ""), rates(1, 1))
	evals.noFixtures = true
	h.rejectedRuns(3)
	_, _, err := h.engine.StartImprovement(context.Background(), store.ScopeOrg, "fix-add", "dashboard", store.Actor{ID: "ana@acme.test"})
	require.NoError(t, err)
	h.drain()
	got := h.proposals(store.ScopeOrg)[0]
	require.Equal(t, store.ProposalReady, got.Status)
	assert.False(t, got.Measured)
	assert.Empty(t, got.EvalRunID)
	assert.Contains(t, got.Note, "no eval fixtures, so there was nothing to measure the proposal against")
	assert.Empty(t, evals.started)
	drafts := h.draftsOf(got)
	require.Len(t, drafts, 1)
	assert.Empty(t, drafts[0].EvalRunID, "the activation gate will ask for an accepted test run of this draft")
}

// The cooldown bounds how often the check proposes for one skill, only new
// evidence counts, and a rejected change is not proposed again: the reason
// is shown to the next proposal, and the same files are recognised.
func TestCooldownAndARejectionIsRemembered(t *testing.T) {
	const reason = "Too vague: say which script, and keep the rubric."
	// The second proposal's answer is only replayed when the reason is in
	// the prompt.
	answer, _ := json.Marshal(map[string]any{"propose": true, "summary": "The same idea again.", "skill_md": improvedSkill, "reason": "",
		"changes": []map[string]any{{"change": "Same change.", "evidence": []string{"E1"}}}})
	recordings := improveAnswer("", improvedSkill, "") + "\n- purpose: improve\n  match: " + fmt.Sprintf("%q", reason) + "\n  turns:\n    - json: " + string(answer) + "\n"
	h, _, _ := improveHarness(t, recordings, rates(1, 1))
	ctx := context.Background()
	now := time.Now()

	h.rejectedRuns(3)
	n, err := h.engine.ImproveTick(ctx, now)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	h.drain()
	first := h.proposals(store.ScopeOrg)[0]
	require.Equal(t, store.ProposalReady, first.Status, first.Note)

	// A maintainer rejects it and says why.
	rejected, err := h.engine.RejectProposal(ctx, first.ID, "bo@acme.test", reason)
	require.NoError(t, err)
	assert.Equal(t, store.ProposalRejected, rejected.Status)
	assert.Equal(t, reason, rejected.Reason)
	assert.Equal(t, "bo@acme.test", rejected.DecidedBy)
	assert.Empty(t, h.draftsOf(first), "the draft of a rejected proposal is removed")
	_, err = h.engine.RejectProposal(ctx, first.ID, "bo@acme.test", "again")
	require.ErrorIs(t, err, core.ErrRejected, "a proposal is decided once")
	assert.Equal(t, 1, h.auditActions("skill.proposal.")["skill.proposal.reject"])

	// The old evidence is spent, and new evidence waits out the cooldown.
	n, err = h.engine.ImproveTick(ctx, now.Add(8*24*time.Hour))
	require.NoError(t, err)
	assert.Zero(t, n, "after the cooldown, without new evidence, nothing is proposed")
	h.rejectedRuns(3)
	n, err = h.engine.ImproveTick(ctx, now.Add(time.Hour))
	require.NoError(t, err)
	assert.Zero(t, n, "new evidence inside the cooldown proposes nothing")
	n, err = h.engine.ImproveTick(ctx, now.Add(6*24*time.Hour))
	require.NoError(t, err)
	assert.Zero(t, n)
	n, err = h.engine.ImproveTick(ctx, now.Add(8*24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, n, "new evidence after the cooldown does")
	h.drain()

	list := h.proposals(store.ScopeOrg)
	require.Len(t, list, 2)
	second := list[0]
	require.Equal(t, store.ProposalNothing, second.Status, second.Note)
	assert.Equal(t, "The same idea again.", second.Summary, "the answer came from the recording that needs the reason in the prompt")
	assert.Contains(t, second.Note, "the same change was rejected by bo@acme.test")
	assert.Contains(t, second.Note, reason)
	assert.Empty(t, h.draftsOf(second))

	// Someone who asks by hand does not wait for the cooldown, and gets the
	// whole window of evidence.
	_, ses, err := h.engine.StartImprovement(ctx, store.ScopeOrg, "fix-add", "cli", store.Actor{ID: "token:ana"})
	require.NoError(t, err)
	h.drain()
	assert.Equal(t, store.SessionSucceeded, h.session(ses.ID).Status)
	assert.Len(t, h.proposals(store.ScopeOrg), 3)
}

// A proposal never stays open with nothing working on it: a session that
// fails closes it, and one cancelled before it ran is closed by the next
// look.
func TestProposalIsClosedWhenItsSessionEnds(t *testing.T) {
	// No recording answers the proposing call: the model call fails in a
	// way a retry cannot fix. (An answer that is not the JSON asked for is
	// refused by the gateway's schema check, which is retried like any
	// transient failure.)
	h, _, _ := improveHarness(t, "\n- purpose: orchestrator\n  turns:\n    - text: \"Nothing to do.\"\n", rates(1, 1))
	ctx := context.Background()
	h.rejectedRuns(3)

	p, ses, err := h.engine.StartImprovement(ctx, store.ScopeOrg, "fix-add", "dashboard", store.Actor{ID: "ana@acme.test"})
	require.NoError(t, err)
	h.drain()
	assert.Equal(t, store.SessionFailed, h.session(ses.ID).Status)
	got, err := h.store.GetProposal(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ProposalFailed, got.Status)
	assert.Contains(t, got.Note, "its session failed")
	assert.Contains(t, got.Note, `no recording for purpose "improve"`)
	assert.Empty(t, h.draftsOf(*got))

	// A failed one does not start the cooldown, and does not block the next.
	p, ses, err = h.engine.StartImprovement(ctx, store.ScopeOrg, "fix-add", "dashboard", store.Actor{ID: "ana@acme.test"})
	require.NoError(t, err)
	require.NoError(t, h.store.RequestCancel(ctx, ses.ID))
	h.drain()
	got, err = h.store.GetProposal(ctx, p.ID)
	require.NoError(t, err)
	require.Equal(t, store.ProposalProposing, got.Status, "nothing ran to close it")
	n, err := h.engine.ImproveTick(ctx, time.Now())
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the check closes it and, with the evidence still there, queues the next")
	got, err = h.store.GetProposal(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ProposalFailed, got.Status)
	assert.Contains(t, got.Note, "its session ended before the proposal was finished")
}

// Turning self-improvement on for the org does not turn it on for a skill it
// does not list, and a skill the evidence is not about gets no proposal.
func TestOnlyCoveredSkillsAreProposedFor(t *testing.T) {
	h, _, _ := improveHarness(t, improveAnswer("", improvedSkill, ""), rates(1, 1))
	ctx := context.Background()
	h.rejectedRuns(3)
	_, _, err := h.engine.StartImprovement(ctx, store.ScopeOrg, "triage", "dashboard", store.Actor{ID: "ana@acme.test"})
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "not turned on for triage")
	_, _, err = h.engine.StartImprovement(ctx, store.ScopeOrg, "no-such-skill", "dashboard", store.Actor{ID: "ana@acme.test"})
	require.ErrorIs(t, err, core.ErrRejected)

	// Every skill is covered now; only the one with evidence is proposed for.
	h.improvement(store.ScopeOrg, config.ImprovementSettings{Enabled: true, MinEvidence: 2})
	n, err := h.engine.ImproveTick(ctx, time.Now())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	all, err := h.store.ListProposals(ctx, store.ProposalFilter{})
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, "fix-add", all[0].Skill)

	// Runs of an older version of the skill are not evidence about this one.
	h.drain()
	_, err = h.engine.RejectProposal(ctx, all[0].ID, "bo@acme.test", "")
	require.NoError(t, err)
	h.putSkill("fix-add", map[string]string{"SKILL.md": fixAddSkill + "Be careful.\n", "goals.yaml": fixAddGoals})
	_, _, err = h.engine.StartImprovement(ctx, store.ScopeOrg, "fix-add", "dashboard", store.Actor{ID: "ana@acme.test"})
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "not enough evidence")
}

// The development stacks replay testdata/recordings/dev/improve.yaml. Its
// proposal for the built-in fix-bug must stay one a proposal may make, and
// every other skill gets nothing to propose.
func TestDevRecordingProposesAChangeWithinTheLimits(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/recordings/dev/improve.yaml")
	require.NoError(t, err)
	var recs []struct {
		Purpose string `yaml:"purpose"`
		Match   string `yaml:"match"`
		Turns   []struct {
			JSON map[string]any `yaml:"json"`
		} `yaml:"turns"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &recs))
	require.Len(t, recs, 2)
	all, problems := skills.LoadDir(builtin.FS, ".")
	require.Empty(t, problems)
	cur := all["fix-bug"]
	require.NotNil(t, cur)
	for _, rec := range recs {
		require.Equal(t, core.ImprovePurpose, rec.Purpose)
		require.Len(t, rec.Turns, 1)
		answer := rec.Turns[0].JSON
		if rec.Match == "" {
			assert.Equal(t, false, answer["propose"])
			continue
		}
		assert.Equal(t, "Skill: fix-bug,", rec.Match, "the prompt starts with the skill's name")
		files := map[string]string{}
		for k, v := range cur.Files {
			files[k] = v
		}
		files["SKILL.md"] = answer["skill_md"].(string)
		next, err := skills.Parse(files)
		require.NoError(t, err)
		change := core.CompareSkills(cur, next)
		assert.Empty(t, change.Widens)
		assert.Empty(t, change.Loosens)
		assert.NotEqual(t, cur.Instructions, next.Instructions)
	}
}

// rejectingGateway rejects a proposal the moment its model call is made, as
// a person deciding while kōjō writes it.
type rejectingGateway struct {
	models.Gateway
	reject func()
}

func (g rejectingGateway) Generate(ctx context.Context, req models.Request) (*models.Response, error) {
	if req.Purpose == core.ImprovePurpose {
		g.reject()
	}
	return g.Gateway.Generate(ctx, req)
}

// A person who rejects a proposal while the model writes it stops it: no
// draft is written, nothing is measured and nobody is told it is ready.
func TestRejectingAProposalWhileItIsWrittenStopsIt(t *testing.T) {
	h, evals, slack := improveHarness(t, improveAnswer("", improvedSkill, ""), rates(1, 1))
	ctx := context.Background()
	h.rejectedRuns(3)
	p, ses, err := h.engine.StartImprovement(ctx, store.ScopeOrg, "fix-add", "dashboard", store.Actor{ID: "ana@acme.test"})
	require.NoError(t, err)
	h.engine.Models = rejectingGateway{Gateway: h.engine.Models, reject: func() {
		_, err := h.engine.RejectProposal(ctx, p.ID, "bo@acme.test", "not now")
		require.NoError(t, err)
	}}
	h.drain()

	got, err := h.store.GetProposal(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ProposalRejected, got.Status)
	assert.Equal(t, "not now", got.Reason)
	assert.Empty(t, h.draftsOf(*got))
	assert.Empty(t, evals.started)
	assert.Empty(t, slack.posts)
	assert.Equal(t, store.SessionSucceeded, h.session(ses.ID).Status)
	assert.Equal(t, "proposal_closed", h.session(ses.ID).Result.Outcome)
}

// An eval of the version in use is reused for a later proposal of the same
// files, for seven days. It ran on the engine settings/agents gave the
// skill then, and the proposal's own eval runs on what the object says
// now, so after an admin changes settings/agents (the organization's, or
// the repository's for a repository's proposal) the two would be measured
// on different engines. A baseline whose sessions pinned other revisions
// of settings/agents than the proposal's eval reads is not reused: the
// version in use is evaluated again.
func TestABaselineFromOtherAgentSettingsIsNotReused(t *testing.T) {
	engines := func(model string) config.AgentSettings {
		return config.AgentSettings{Engines: map[string]config.EngineConfig{"claude-code": {Credential: "anthropic", Model: model,
			Price: &config.EnginePrice{InputPerMTok: 3, OutputPerMTok: 15}}}}
	}
	for name, scope := range map[string]string{"the organization's proposal": store.ScopeOrg, "a repository's proposal": store.RepoScope(repoID)} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			// The proposal passes fewer cases than the version in use, so it
			// is closed and the version in use stays what it was.
			f, _ := newForgeWith(t, map[string]string{"README.md": "The adder.\n"})
			h, evals, _ := improveHarnessOn(t, improveAnswer("", improvedSkill, ""), rates(1, 0.5), map[string]forge.Forge{"forgejo": f})
			evals.cfg = h.cfg
			put := func(scope, object string, v any) {
				t.Helper()
				_, err := h.cfg.Put(ctx, scope, object, v, "admin@acme.test", "")
				require.NoError(t, err)
			}
			if scope != store.ScopeOrg {
				enableRepo(t, h, config.RepoEntry{})
				h.improvement(scope, config.ImprovementSettings{Enabled: true, Skills: []string{"fix-add"}})
			}
			put(store.ScopeOrg, config.ObjAgents, engines("claude-opus-5-5"))
			propose := func() store.Proposal {
				t.Helper()
				for i := 0; i < 3; i++ {
					h.rejectedRunOn(repoOf(scope), `check "tests pass" failed (exit 1)`, "expected 5, got 6")
				}
				evals.started = nil
				_, _, err := h.engine.StartImprovement(ctx, scope, "fix-add", "cli", store.Actor{ID: "token:ana"})
				require.NoError(t, err)
				h.drain()
				got := h.proposals(scope)[0]
				require.Equal(t, store.ProposalDidNotHoldUp, got.Status, got.Note)
				return got
			}
			both := []string{store.ProposalAuthor, core.BaselineAuthor}

			first := propose()
			assert.Equal(t, both, evals.started)

			// Nothing an eval's engine depends on changed: the baseline is reused.
			put(store.ScopeOrg, config.ObjLimits, config.Limits{Triggers: map[string]config.TriggerLimit{store.KindChat: {MaxRunning: 3}}})
			second := propose()
			assert.Equal(t, []string{store.ProposalAuthor}, evals.started, "the version in use is not evaluated again")
			assert.Equal(t, first.BaselineRunID, second.BaselineRunID)

			// An admin changes the scope's settings/agents.
			if scope == store.ScopeOrg {
				put(scope, config.ObjAgents, engines("claude-sonnet-5-5"))
			} else {
				put(scope, config.ObjAgents, config.AgentSettings{Skills: map[string]string{"fix-add": "claude-code"}})
			}
			third := propose()
			assert.Equal(t, both, evals.started, "the version in use is evaluated again, on what the proposal's eval reads")
			assert.NotEqual(t, first.BaselineRunID, third.BaselineRunID)

			// The new baseline is reused in its turn.
			fourth := propose()
			assert.Equal(t, []string{store.ProposalAuthor}, evals.started)
			assert.Equal(t, third.BaselineRunID, fourth.BaselineRunID)

			if scope != store.ScopeOrg {
				// The organization's object is under a repository's, so its change counts too.
				put(store.ScopeOrg, config.ObjAgents, engines("claude-sonnet-5-5"))
				assert.NotEqual(t, third.BaselineRunID, propose().BaselineRunID)
				assert.Equal(t, both, evals.started)
			}
		})
	}
}

// A baseline whose sessions cannot be read says nothing about the engine
// it ran on, so it is not reused.
func TestABaselineWithoutItsSessionsIsNotReused(t *testing.T) {
	h, evals, _ := improveHarness(t, improveAnswer("", improvedSkill, ""), rates(1, 0.5))
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		h.rejectedRuns(3)
		evals.started = nil
		_, _, err := h.engine.StartImprovement(ctx, store.ScopeOrg, "fix-add", "cli", store.Actor{ID: "token:ana"})
		require.NoError(t, err)
		h.drain()
		assert.Equal(t, []string{store.ProposalAuthor, core.BaselineAuthor}, evals.started, "proposal %d", i+1)
	}
}

// repoOf is the repository of a repository's scope, and empty for the org's.
func repoOf(scope string) string {
	repo, _ := strings.CutPrefix(scope, "repo:")
	if scope == store.ScopeOrg {
		return ""
	}
	return repo
}
