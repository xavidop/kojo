package core_test

import (
	"context"
	"encoding/json"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

const probeSkill = `---
name: probe
description: Probe the code from before the pull request.
model_tier: strong
tools: [exec, write_file]
---

Probe.
`

const probeRecordings = `
- purpose: subagent:probe
  turns:
    - text: "Probed."
`

// prFixture is a repository whose main branch and pull request #1 live in
// git: the pull request branches off main's first commit (start) and fixes
// add.sh; main then moves on by ahead commits.
type prFixture struct {
	f     *gitForge
	h     *harness
	repo  forge.Repo
	start string // main's first commit: the merge base
	head  string // the pull request's head
}

// goals gets the merge base; withBaseSHA sets the pull request's BaseSHA to
// it, as GitHub's base.sha does.
func newPRFixture(t *testing.T, recordings string, goals func(start string) string, ahead int, orphan, withBaseSHA bool) *prFixture {
	t.Helper()
	f := newGitForge(t, "github")
	x := &prFixture{f: f, repo: f.addRepo("acme/adder", adderFiles)}
	x.start = f.head(x.repo, "main")
	dir := f.dirs[x.repo.Path]
	if orphan {
		tree, err := f.run(dir, nil, nil, "rev-parse", "main^{tree}")
		require.NoError(t, err)
		x.head, err = f.run(dir, nil, nil, "commit-tree", tree, "-m", "unrelated")
		require.NoError(t, err)
	} else {
		// A person's branch: in git only, as the fake forge refuses to
		// write anything but kōjō's own.
		_, err := f.run(dir, nil, nil, "update-ref", "refs/heads/feature", x.start)
		require.NoError(t, err)
		x.head = f.push(x.repo, "feature", "fix add", map[string]string{"add.sh": "#!/bin/sh\necho $(( $1 + $2 ))\n"})
	}
	if ahead > 0 {
		// main moves on by ahead commits, in one shell rather than one git
		// process tree per commit.
		cmd := exec.Command("sh", "-c", `set -e
c=$(git rev-parse main)
t=$(git rev-parse 'main^{tree}')
i=0
while [ "$i" -lt "$AHEAD" ]; do
  c=$(git -c user.name=t -c user.email=t@t commit-tree "$t" -p "$c" -m "main $i")
  i=$((i + 1))
done
git update-ref refs/heads/main "$c"`)
		cmd.Dir, cmd.Env = dir, append(cmd.Environ(), "AHEAD="+strconv.Itoa(ahead))
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	_, err := f.run(dir, nil, nil, "update-ref", "refs/pull/1/head", x.head)
	require.NoError(t, err)
	f.SeedCommit(x.repo, "feature", "fix add", nil) // the fake's record of the branch
	pr := forge.PullRequest{Title: "fix add", Head: "feature", Base: "main", Author: "ana"}
	if withBaseSHA {
		pr.BaseSHA = x.start
	}
	n := f.AddPR(x.repo, pr)
	require.Equal(t, 1, n)

	x.h = newHarness(t, recordings, map[string]forge.Forge{"github": f}, nil)
	x.h.putSkill("probe", map[string]string{"SKILL.md": probeSkill, "goals.yaml": goals(x.start)})
	putRepos(t, x.h, map[string]config.RepoEntry{fuRepoID: {Enabled: true}})
	return x
}

// run runs the probe skill on pull request #1 and returns the session.
func (x *prFixture) run(t *testing.T, dryRun bool) *store.Session {
	t.Helper()
	ses, err := x.h.engine.Submit(context.Background(), store.Request{Surface: "github", Kind: store.KindMention, Repo: fuRepoID,
		Number: 1, IsPR: true, Skill: "probe", Title: "fix add", Text: "probe it", DryRun: dryRun,
		Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	x.h.drain()
	return x.h.session(ses.ID)
}

// probeCheckpoint is what these tests read of a session's checkpoint.
type probeCheckpoint struct {
	PRBase        string `json:"pr_base"`
	PRBaseMissing string `json:"pr_base_missing"`
	Results       []struct {
		Checks     []core.CheckResult `json:"checks"`
		Unverified []string           `json:"unverified"`
	} `json:"results"`
}

func checkpointOf(t *testing.T, ses *store.Session) probeCheckpoint {
	t.Helper()
	var cp probeCheckpoint
	require.NoError(t, json.Unmarshal(ses.Checkpoint, &cp))
	require.Len(t, cp.Results, 1)
	return cp
}

func baseGoals(sha string) string {
	return `max_attempts: 1
checks:
  - name: base
    run: test "$KOJO_PR_BASE" = ` + sha + ` && test "$KOJO_ON_BASE" = 1
    on_base: true
`
}

func TestOnBaseFindsTheMergeBaseOfAPullRequest(t *testing.T) {
	t.Parallel()
	x := newPRFixture(t, probeRecordings, baseGoals, 1, false, false)
	ses := x.run(t, true)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	cp := checkpointOf(t, ses)
	assert.Equal(t, x.start, cp.PRBase)
	require.Len(t, cp.Results[0].Checks, 1)
	c := cp.Results[0].Checks[0]
	assert.True(t, c.Passed, c.Output)
	assert.True(t, c.OnBase)
	assert.False(t, c.Skipped)

	var found bool
	for _, st := range x.h.steps(ses.ID) {
		if st.Name == "find where the pull request starts" {
			found = true
			assert.Equal(t, "ok", st.Status, st.Error)
		}
	}
	assert.True(t, found, "finding the merge base is a step of the replay")
}

func TestOnBaseFallsBackToTheBaseSHA(t *testing.T) {
	t.Parallel()
	x := newPRFixture(t, probeRecordings, baseGoals, 205, false, true)
	ses := x.run(t, true)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	cp := checkpointOf(t, ses)
	assert.Equal(t, x.start, cp.PRBase, "found through the pull request's base SHA: main moved %d commits on", 205)
	assert.True(t, cp.Results[0].Checks[0].Passed, cp.Results[0].Checks[0].Output)
}

// A result with an unverified check is published as a draft, whatever the
// merge policy would have done with it.
func TestUnverifiedIsPublishedAsADraft(t *testing.T) {
	t.Parallel()
	const recordings = `
- purpose: subagent:probe
  turns:
    - tool_calls:
        - { name: write_file, input: { path: tests/probe_test.sh, content: "true\n" } }
    - text: "Added tests/probe_test.sh."
`
	x := newPRFixture(t, recordings, baseGoals, 0, true, false)
	ctx := context.Background()
	putRepos(t, x.h, map[string]config.RepoEntry{fuRepoID: {Enabled: true, AllowAutoMerge: true}})
	_, err := x.h.cfg.Put(ctx, store.ScopeOrg, config.ObjMergePolicy,
		config.MergePolicy{Mode: config.MergeAuto, Risk: config.RiskPolicy{LowBelow: 0.5, HighAbove: 0.8}}, "test", "")
	require.NoError(t, err)
	x.f.SetProtection(x.repo, "feature", forge.Protection{Protected: true, RequiredChecks: []string{"ci"}})

	ses := x.run(t, false)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	require.NotNil(t, ses.Result)
	assert.True(t, ses.Result.Passed, "an unverified check does not reject the work")
	prs := x.f.callsOf("OpenPR")
	require.Len(t, prs, 1)
	assert.True(t, prs[0].PR.Draft)
	assert.Contains(t, prs[0].PR.Body, "could not be verified")
	assert.Contains(t, prs[0].PR.Body, "no merge base of the pull request and main within 200 commits")
	assert.Empty(t, x.f.callsOf("MergePR"))
}

// A follow-up round with an unverified check is pushed only to a draft:
// on a pull request ready for review it is not pushed.
func TestUnverifiedFollowUpRoundPushesOnlyToADraft(t *testing.T) {
	t.Parallel()
	x := newFollowUpFixture(t, followUpRecordings, config.RepoEntry{}, nil, store.Request{})
	x.f.SetDraft(x.repo, x.pr, false)
	// main is replaced by a history the pull request shares nothing with,
	// so its merge base cannot be found.
	dir := x.f.dirs[x.repo.Path]
	tree, err := x.f.run(dir, nil, nil, "rev-parse", "main^{tree}")
	require.NoError(t, err)
	orphan, err := x.f.run(dir, nil, nil, "commit-tree", tree, "-m", "rewritten")
	require.NoError(t, err)
	_, err = x.f.run(dir, nil, nil, "update-ref", "refs/heads/main", orphan)
	require.NoError(t, err)
	x.h.putSkill("change", map[string]string{"SKILL.md": changeSkill,
		"goals.yaml": "max_attempts: 1\nchecks:\n  - name: base\n    run: \"true\"\n    on_base: true\n"})
	pushes := len(x.f.callsOf("CommitFiles"))

	require.NoError(t, x.mention("bob", "@kojo-bot add notes", "d-1"))
	x.h.drain()
	rounds := x.followUps(t)
	require.Len(t, rounds, 1)
	ses := rounds[0]
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	cp := checkpointOf(t, &ses)
	assert.Contains(t, cp.PRBaseMissing, "no merge base")
	assert.Len(t, x.f.callsOf("CommitFiles"), pushes, "nothing is pushed to a pull request ready for review")
	comments := x.comments(t)
	assert.Contains(t, comments[len(comments)-1], "Nothing was pushed: a check of the goal critic could not be verified")
}

// The judge of a session on a pull request reads the pull request's diff:
// the recording answers only a prompt that holds a marker found nowhere
// but in that diff.
func TestTheJudgeReadsThePullRequestDiff(t *testing.T) {
	t.Parallel()
	const recordings = `
- purpose: subagent:probe
  turns:
    - text: "Probed."
- purpose: judge:probe
  match: "PR_DIFF_MARKER_7"
  turns:
    - json: { pass: true, unmet: [], feedback: "" }
`
	goals := func(string) string {
		return "max_attempts: 1\njudge:\n  rubric: |\n    - The report follows from the pull request.\n"
	}
	x := newPRFixture(t, recordings, goals, 1, false, false)
	x.f.SetPRDiff(x.repo, 1, "--- a/add.sh\n+++ b/add.sh\n@@ -1 +1 @@\n-# PR_DIFF_MARKER_7 old\n+# new\n")
	ses := x.run(t, true)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	assert.True(t, ses.Result.Passed, ses.Result.Report)
}

func TestOnBaseWithNoMergeBaseIsUnverified(t *testing.T) {
	t.Parallel()
	x := newPRFixture(t, probeRecordings, baseGoals, 0, true, false)
	ses := x.run(t, true)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	cp := checkpointOf(t, ses)
	assert.Empty(t, cp.PRBase)
	assert.Contains(t, cp.PRBaseMissing, "main")
	assert.Contains(t, cp.PRBaseMissing, "200")
	c := cp.Results[0].Checks[0]
	assert.True(t, c.Unverified)
	assert.False(t, c.Passed)
	require.Len(t, cp.Results[0].Unverified, 1)
	assert.True(t, strings.HasPrefix(cp.Results[0].Unverified[0], `check "base": unverified: no merge base`), cp.Results[0].Unverified[0])
}
