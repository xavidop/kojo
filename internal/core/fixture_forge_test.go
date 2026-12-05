package core_test

import (
	"context"
	"fmt"
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

const readIssueSkill = `---
name: read-issue
description: Read an issue and comment on it.
tools: [get_issue, list_issues, comment]
---

Read the issue and say what it is about.
`

const readIssueRecordings = `
- purpose: subagent:read-issue
  turns:
    - tool_calls:
        - { name: get_issue, input: { number: 4 } }
        - { name: list_issues, input: { state: all } }
    - tool_calls:
        - { name: comment, input: { body: "This is about empty input." } }
    - text: "Issue #4 reports a crash on empty input."
`

// The forge tools of an eval session read the forge its fixture seeds. The
// session is a dry run, so its comment is recorded and never reaches it.
func TestEvalSessionsReadTheirFixturesForge(t *testing.T) {
	seeded := forgetest.New("fixture")
	repo := seeded.AddRepo("read-issue/case", "", nil)
	seeded.AddIssue(repo, forge.Issue{Number: 4, Title: "Crash on empty input", Author: "bea"})

	for name, tc := range map[string]struct {
		open    func(string) (forge.Forge, forge.Repo, error)
		readErr string
	}{
		"seeded": {open: func(string) (forge.Forge, forge.Repo, error) { return seeded, repo, nil }},
		"none":   {readErr: "this session has no repository on a forge"},
		"not seeded": {open: func(n string) (forge.Forge, forge.Repo, error) {
			return nil, forge.Repo{}, fmt.Errorf("%s: %w", n, forge.ErrNotFound)
		}, readErr: "this session has no repository on a forge"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, readIssueRecordings, nil, nil)
			h.putSkill("read-issue", map[string]string{"SKILL.md": readIssueSkill, "goals.yaml": "max_attempts: 1\n"})
			var opened []string
			if tc.open != nil {
				h.engine.FixtureForge = func(n string) (forge.Forge, forge.Repo, error) {
					opened = append(opened, n)
					return tc.open(n)
				}
			}
			ses, err := h.engine.Submit(context.Background(), store.Request{Surface: "eval", Kind: store.KindEval, Skill: "read-issue",
				Text: "Read issue #4.", Number: 4, DryRun: true, Inputs: map[string]string{"KOJO_FIXTURE": "read-issue/case"},
				Actor: store.Actor{ID: "ana", Trusted: true}})
			require.NoError(t, err)
			h.drain()
			got := h.session(ses.ID)
			require.Equal(t, store.SessionSucceeded, got.Status, got.Error)

			tools := map[string]store.Step{}
			for _, s := range h.steps(ses.ID) {
				if s.Kind == store.StepTool {
					tools[s.Name] = s
				}
			}
			require.Contains(t, tools, "get_issue")
			if tc.readErr != "" {
				assert.Contains(t, tools["get_issue"].Error, tc.readErr)
				assert.Contains(t, tools["list_issues"].Error, tc.readErr)
			} else {
				assert.Empty(t, tools["get_issue"].Error)
				assert.Contains(t, string(tools["get_issue"].Output), "Crash on empty input")
				assert.Contains(t, string(tools["list_issues"].Output), `"number":4`)
				assert.Contains(t, string(tools["comment"].Output), "dry run")
				assert.Equal(t, []string{"read-issue/case"}, opened, "opened once for the run, by fixture name")
				assert.Empty(t, seeded.Calls(), "nothing is written to a fixture's forge")
			}
		})
	}
}

// An eval case on a pull request with a diff gets a base commit, the diff
// applied in reverse to repo/, so an on_base check has a merge base.
func TestFixturePullRequestHasABaseCommit(t *testing.T) {
	const fixtureProbe = `---
name: probe
description: Probe the fixture's base.
tools: [exec]
---

Probe.
`
	onBase := "max_attempts: 1\nchecks:\n  - name: base\n    run: test \"$(cat a.sh)\" = v1 && test -n \"$KOJO_PR_BASE\"\n    on_base: true\n"
	run := func(t *testing.T, diff string, goals ...string) *store.Session {
		t.Helper()
		seeded := forgetest.New("fixture")
		repo := seeded.AddRepo("probe/case", "", nil)
		seeded.SeedCommit(repo, "feature", "change", nil)
		require.Equal(t, 3, seeded.AddPR(repo, forge.PullRequest{Number: 3, Title: "a.sh: v2", Head: "feature"}))
		seeded.SetPRDiff(repo, 3, diff)
		h := newHarness(t, probeRecordings, nil, nil)
		h.putSkill("probe", map[string]string{"SKILL.md": fixtureProbe, "goals.yaml": append(goals, onBase)[0]})
		h.engine.FixtureForge = func(string) (forge.Forge, forge.Repo, error) { return seeded, repo, nil }
		h.engine.Fixtures = func(string) (fs.FS, error) {
			return fstest.MapFS{"a.sh": {Data: []byte("v2\n"), Mode: 0o644}}, nil
		}
		ses, err := h.engine.Submit(context.Background(), store.Request{Surface: "eval", Kind: store.KindEval, Skill: "probe",
			Text: "Probe #3.", Number: 3, IsPR: true, DryRun: true, Inputs: map[string]string{"KOJO_FIXTURE": "probe/case"},
			Actor: store.Actor{ID: "ana", Trusted: true}})
		require.NoError(t, err)
		h.drain()
		return h.session(ses.ID)
	}

	ses := run(t, "--- a/a.sh\n+++ b/a.sh\n@@ -1 +1 @@\n-v1\n+v2\n")
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	require.NotNil(t, ses.Result)
	assert.True(t, ses.Result.Passed, ses.Result.Report)
	assert.Contains(t, ses.Result.Report, "check `base`: passed (on the code from before the pull request)")

	t.Run("does not apply", func(t *testing.T) {
		ses := run(t, "--- a/a.sh\n+++ b/a.sh\n@@ -1 +1 @@\n-v1\n+v3\n")
		require.Equal(t, store.SessionFailed, ses.Status)
		assert.Contains(t, ses.Error, "does not apply in reverse")
		assert.Contains(t, ses.Error, "probe/case")
	})

	// A case written before base commits existed, for a skill with no
	// on_base check (a review, a triage), does not need one: it runs as
	// it did, on repo/.
	t.Run("does not apply, no on_base check", func(t *testing.T) {
		ses := run(t, "--- a/a.sh\n+++ b/a.sh\n@@ -1 +1 @@\n-v1\n+v3\n",
			"max_attempts: 1\nchecks:\n  - name: head\n    run: test \"$(cat a.sh)\" = v2\n")
		require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
		require.NotNil(t, ses.Result)
		assert.True(t, ses.Result.Passed, ses.Result.Report)
	})
}
