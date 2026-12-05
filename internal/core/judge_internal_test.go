package core

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

// judgeRun is an eval session on pull request number whose fixture forge
// holds the pull request with diff.
func judgeRun(t *testing.T, isPR bool, diff string) (*run, *forgetest.Fake, forge.Repo) {
	t.Helper()
	f := forgetest.New("fixture")
	repo := f.AddRepo("write-tests/case", "", nil)
	f.SeedCommit(repo, "feature", "change", nil)
	require.Equal(t, 4, f.AddPR(repo, forge.PullRequest{Number: 4, Title: "count: --unique", Head: "feature"}))
	f.SetPRDiff(repo, 4, diff)
	r := &run{e: &Engine{FixtureForge: func(string) (forge.Forge, forge.Repo, error) { return f, repo, nil }},
		ses: &store.Session{ID: "ses_1", Request: store.Request{Number: 4, IsPR: isPR, Inputs: map[string]string{"KOJO_FIXTURE": "write-tests/case"}}},
		st:  &state{}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return r, f, repo
}

func judgeAgent() *agent {
	return &agent{sk: &skills.Skill{Meta: skills.Meta{Name: "write-tests"}, Goals: skills.Goals{Judge: &skills.Judge{Rubric: "- The tests exercise the change."}}}}
}

func TestJudgeInputHasThePullRequestDiff(t *testing.T) {
	t.Parallel()
	diff := "+FIRST\n" + strings.Repeat("+a line of the pull request's change\n", 200<<10/36) + "+LAST\n"
	r, _, _ := judgeRun(t, true, diff)
	v := &verdict{Passed: true, Diff: &diffInfo{}}
	in := r.judgeInput(context.Background(), judgeAgent(), v, "write tests", "report")
	m := regexp.MustCompile(`(?s)<pull_request_diff-([a-z0-9]+)>\n(.*)\n</pull_request_diff-([a-z0-9]+)>`).FindStringSubmatch(in)
	require.NotNil(t, m, "the pull request's diff is fenced as untrusted data")
	assert.Equal(t, m[1], m[3])
	assert.Contains(t, m[2], "+FIRST")
	assert.Contains(t, m[2], "+LAST")
	assert.Contains(t, m[2], "…", "the middle is cut")
	assert.LessOrEqual(t, len(m[2]), 60<<10+64)

	t.Run("read once", func(t *testing.T) {
		t.Parallel()
		r, f, repo := judgeRun(t, true, "+x\n")
		r.judgeInput(context.Background(), judgeAgent(), v, "t", "r")
		f.SetPRDiff(repo, 4, "+changed\n")
		assert.Contains(t, r.judgeInput(context.Background(), judgeAgent(), v, "t", "r"), "+x")
	})
	t.Run("an issue has none", func(t *testing.T) {
		t.Parallel()
		r, _, _ := judgeRun(t, false, diff)
		assert.NotContains(t, r.judgeInput(context.Background(), judgeAgent(), v, "t", "r"), "pull_request_diff")
	})
	t.Run("a diff that cannot be read", func(t *testing.T) {
		t.Parallel()
		r, f, _ := judgeRun(t, true, diff)
		f.SetError("GetPRDiff", errors.New("forge down"))
		in := r.judgeInput(context.Background(), judgeAgent(), v, "t", "r")
		assert.NotContains(t, in, "pull_request_diff")
		assert.Contains(t, in, "The pull request's diff could not be read.")
	})
}
