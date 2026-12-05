package forge_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/surfaces/forge"
)

func TestCheckPullRequestBranch(t *testing.T) {
	repo := forge.Repo{Forge: "github", Path: "acme/adder"}
	ok := forge.PullRequest{Number: 7, State: forge.PROpen, Head: "feature", HeadRepo: "acme/adder"}
	cases := map[string]struct {
		edit   func(*forge.PullRequest)
		branch string
		refuse bool
	}{
		"its own head":                   {nil, "feature", false},
		"head repo differs only by case": {func(p *forge.PullRequest) { p.HeadRepo = "Acme/Adder" }, "feature", false},
		"closed":                         {func(p *forge.PullRequest) { p.State = forge.PRClosed }, "feature", true},
		"merged":                         {func(p *forge.PullRequest) { p.State = forge.PRMerged }, "feature", true},
		"another branch":                 {nil, "other", true},
		"a fork":                         {func(p *forge.PullRequest) { p.Fork = true }, "feature", true},
		"unknown head repo":              {func(p *forge.PullRequest) { p.HeadRepo = "" }, "feature", true},
		"another repo":                   {func(p *forge.PullRequest) { p.HeadRepo = "ana/adder" }, "feature", true},
		"the default branch":             {func(p *forge.PullRequest) { p.Head = "main" }, "main", true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			pr := ok
			if c.edit != nil {
				c.edit(&pr)
			}
			err := forge.CheckPullRequestBranch(repo, "main", &pr, c.branch)
			if c.refuse {
				assert.ErrorIs(t, err, forge.ErrBranchRefused)
				assert.Contains(t, err.Error(), "#7", "the reason names the pull request")
				return
			}
			assert.NoError(t, err)
		})
	}
	assert.ErrorIs(t, forge.CheckPullRequestBranch(repo, "main", nil, "feature"), forge.ErrBranchRefused,
		"no pull request is no permission")
}

func TestTargetPullRequest(t *testing.T) {
	_, ok := forge.TargetPullRequest(context.Background())
	assert.False(t, ok)
	_, ok = forge.TargetPullRequest(forge.WithTargetPullRequest(context.Background(), 0))
	assert.False(t, ok)
	n, ok := forge.TargetPullRequest(forge.WithTargetPullRequest(context.Background(), 7))
	assert.True(t, ok)
	assert.Equal(t, 7, n)
}
