package core

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/agents"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

// A history session's policy keeps nothing that reaches the forge: its
// host, its subdomains, GitHub's content hosts, wildcards that cover them,
// and its credential. Package registries and other credentials stay.
func TestHistoryPolicyLeavesTheForgeOut(t *testing.T) {
	kit := sandbox.Policy{
		EgressAllow: []string{"proxy.golang.org", "github.com", "api.github.com", "codeload.github.com", "raw.githubusercontent.com",
			"*.githubusercontent.com", "*.com", "registry.npmjs.org", "gitlab.com"},
		Credentials: []sandbox.CredentialRef{{Name: "github", Hosts: []string{"api.github.com"}}, {Name: "npm", Hosts: []string{"registry.npmjs.org"}}},
	}
	got := withoutForge(kit, "https://github.com/acme/api.git", "github")
	assert.Equal(t, []string{"proxy.golang.org", "registry.npmjs.org", "gitlab.com"}, got.EgressAllow)
	assert.Equal(t, []sandbox.CredentialRef{{Name: "npm", Hosts: []string{"registry.npmjs.org"}}}, got.Credentials)

	got = withoutForge(kit, "https://gitlab.com/acme/api.git", "gitlab")
	assert.NotContains(t, got.EgressAllow, "gitlab.com")
	assert.NotContains(t, got.EgressAllow, "*.com")
	assert.Contains(t, got.EgressAllow, "github.com", "another forge's host is the kit's business")

	sk := &skills.Skill{Kit: skills.Kit{Egress: skills.Egress{Allow: kit.EgressAllow}, Credentials: kit.Credentials}}
	r := &run{ses: &store.Session{Repo: "github/acme/api", Request: store.Request{History: &store.HistoryRequest{}}},
		st: &state{CloneURL: "https://github.com/acme/api.git"}}
	assert.Equal(t, withoutForge(kit, r.st.CloneURL, "github"), r.policyFor(sk), "every policy of the session is without the forge")
	fetch := r.historyFetchPolicy()
	assert.Equal(t, []string{"github.com"}, fetch.EgressAllow)
	require.Len(t, fetch.Credentials, 1)
	assert.Equal(t, "github", fetch.Credentials[0].Name)
	creds := r.withHistoryCredentials([]sandbox.CredentialRef{{Name: "npm"}})
	assert.Len(t, creds, 2, "the sandbox is created with the clone credential, for drivers that fix routes at creation")
}

// A host is matched as it is written, its ASCII letters in any case, and an
// entry written outside ASCII is left out of a history session's policy
// whatever it is: kōjō matches no such host (strings.ToLower took gİthub.com
// for github.com), and what IDNA makes of it is a name nobody checked.
func TestHistoryPolicyLeavesOutAHostOutsideASCII(t *testing.T) {
	kit := sandbox.Policy{EgressAllow: []string{"gİthub.com", "gıthub.com", "GitHub.com", "*.GITHUBUSERCONTENT.com", "registry.npmjs.org", "a%b.example"}}
	got := withoutForge(kit, "https://GitHub.com/acme/api.git", "github")
	assert.Equal(t, []string{"registry.npmjs.org"}, got.EgressAllow)
}

// What the resolver read from the default branch as it is today is dropped
// as soon as a history session loads: on a resume the sandbox is not cloned
// again, so nothing would replace it.
func TestHistorySessionForgetsTodaysKnowledge(t *testing.T) {
	r := &run{ses: &store.Session{Request: store.Request{History: &store.HistoryRequest{}}}, set: &skills.Set{AgentsMD: "today", Knowledge: "today"}}
	r.forgetLaterKnowledge()
	assert.Empty(t, r.set.AgentsMD)
	assert.Empty(t, r.set.Knowledge)
	other := &run{ses: &store.Session{}, set: &skills.Set{AgentsMD: "today"}}
	other.forgetLaterKnowledge()
	assert.Equal(t, "today", other.set.AgentsMD)
}

func TestFrozenForge(t *testing.T) {
	ctx := context.Background()
	cutoff := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	fake := forgetest.New("forgejo")
	repo := fake.AddRepo("acme/app", "", nil)
	fake.SeedCommit(repo, "b", "b", nil)
	fake.AddIssue(repo, forge.Issue{Number: 1, Title: "bug", State: "closed", CreatedAt: cutoff.Add(-time.Hour), UpdatedAt: cutoff.Add(time.Hour)})
	fake.AddPR(repo, forge.PullRequest{Number: 2, Title: "fix", Head: "b", State: forge.PRMerged, CreatedAt: cutoff, MergedAt: cutoff.Add(time.Hour), UpdatedAt: cutoff.Add(time.Hour)})
	fake.AddPR(repo, forge.PullRequest{Number: 3, Title: "closed early", Head: "b", State: forge.PRClosed, CreatedAt: cutoff.Add(-3 * time.Hour), UpdatedAt: cutoff.Add(-2 * time.Hour)})
	fake.AddIssue(repo, forge.Issue{Number: 4, Title: "later", CreatedAt: cutoff.Add(time.Minute)})
	f := &frozenForge{Forge: fake, issue: 1, fixPR: 2, cutoff: cutoff, base: "abc"}

	is, err := f.GetIssue(ctx, repo, 1)
	require.NoError(t, err)
	assert.Equal(t, "open", is.State)
	assert.True(t, is.UpdatedAt.Before(cutoff))
	_, err = f.GetIssue(ctx, repo, 4)
	assert.ErrorIs(t, err, forge.ErrNotFound)
	_, err = f.ListComments(ctx, repo, 2)
	assert.ErrorIs(t, err, forge.ErrNotFound)

	open, err := f.ListIssues(ctx, repo, forge.ListIssuesOptions{})
	require.NoError(t, err)
	require.Len(t, open, 1, "the issue was open then, the later one did not exist")
	assert.Equal(t, 1, open[0].Number)

	closed, err := f.ListPullRequests(ctx, repo, forge.ListPullRequestsOptions{State: forge.PRClosed})
	require.NoError(t, err)
	require.Len(t, closed, 1)
	assert.Equal(t, 3, closed[0].Number)
	all, err := f.ListPullRequests(ctx, repo, forge.ListPullRequestsOptions{State: forge.PRAll})
	require.NoError(t, err)
	assert.Len(t, all, 1, "never the fix")

	for _, err := range []error{
		func() error { _, err := f.Comment(ctx, repo, 1, "x"); return err }(),
		f.CreateBranch(ctx, repo, "kojo/x", "abc"),
		func() error { _, err := f.CommitFiles(ctx, repo, "kojo/x", "m", nil); return err }(),
		func() error { _, err := f.OpenPR(ctx, repo, forge.PRRequest{}); return err }(),
		f.UpdatePR(ctx, repo, 1, "t", "b"),
		f.MergePR(ctx, repo, 3, "merge", ""),
		func() error { _, err := f.GetFile(ctx, repo, "main", "x"); return err }(),
		func() error { _, err := f.ListFiles(ctx, repo, "main", ""); return err }(),
	} {
		assert.ErrorIs(t, err, errFrozen)
	}
	assert.Empty(t, fake.Calls(), "nothing was written")
}

// A history eval sees no label history: the forge reports who added a label
// as it is now, after the cutoff.
func TestFrozenForgeKnowsNoLabelAdder(t *testing.T) {
	fake := forgetest.New("forgejo")
	repo := fake.AddRepo("acme/app", "", nil)
	fake.SeedCommit(repo, "b", "b", nil)
	n := fake.AddPR(repo, forge.PullRequest{Title: "fix", Head: "b"})
	fake.AddLabel(repo, n, "kojo:commit", "bob")
	f := &frozenForge{Forge: fake, issue: 1, fixPR: 99, cutoff: time.Now().Add(time.Hour), base: "abc"}

	by, err := f.LabelAddedBy(context.Background(), repo, n, "kojo:commit")
	require.NoError(t, err)
	assert.Empty(t, by)
}

// An engine's egress and a command MCP server's egress and credentials are
// added to a policy during a run; in a history session they are kept off the
// forge like the kit's, and a credential left with no host goes. Another
// session keeps them whole.
func TestHistorySessionKeepsTheForgeOutOfEngineAndMCPEgress(t *testing.T) {
	const clone = "https://github.com/acme/api.git"
	newRun := func(history bool) *run {
		r := &run{ses: &store.Session{Repo: "github/acme/api"}, st: &state{CloneURL: clone}}
		if history {
			r.ses.Request.History = &store.HistoryRequest{}
		}
		return r
	}
	engine := func(r *run) sandbox.Policy {
		ad, ok := agents.Get("claude-code")
		require.True(t, ok)
		c := &cliRun{r: r, ch: engineChoice{Name: "claude-code", Adapter: ad, Cfg: config.EngineConfig{Egress: []string{"github.com", "tools.example.com"}}}}
		return c.enginePolicy()(sandbox.Policy{})
	}
	srv := config.NamedMCPServer{Name: "gh", MCPServer: config.MCPServer{
		Egress: []string{"api.github.com", "tools.example.com"},
		Env:    map[string]config.MCPEnv{"GH_TOKEN": {Credential: "ghtok", Hosts: []string{"api.github.com"}}},
	}}

	got := engine(newRun(true))
	assert.Contains(t, got.EgressAllow, "tools.example.com")
	assert.NotContains(t, got.EgressAllow, "github.com")
	got = engine(newRun(false))
	assert.Contains(t, got.EgressAllow, "github.com")

	// The engine's own API host and key, when a base_url puts them on the
	// forge, go the same way.
	onForge := func(r *run) sandbox.Policy {
		ad, ok := agents.Get("claude-code")
		require.True(t, ok)
		c := &cliRun{r: r, ch: engineChoice{Name: "claude-code", Adapter: ad,
			Cfg: config.EngineConfig{Credential: "anthropic", BaseURL: "https://models.github.com"}}}
		return c.enginePolicy()(sandbox.Policy{})
	}
	got = onForge(newRun(true))
	assert.Empty(t, got.EgressAllow, "the API host is the forge's")
	assert.Empty(t, got.Credentials, "and the key had that host only")
	got = onForge(newRun(false))
	assert.Equal(t, []string{"models.github.com"}, got.EgressAllow)
	require.Len(t, got.Credentials, 1)
	assert.Equal(t, "anthropic", got.Credentials[0].Name)
	assert.Equal(t, []string{"models.github.com"}, got.Credentials[0].Hosts)

	got = newRun(true).withServer(sandbox.Policy{}, srv)
	assert.Equal(t, []string{"tools.example.com"}, got.EgressAllow)
	assert.Empty(t, got.Credentials, "the credential was on the forge's host only")
	got = newRun(false).withServer(sandbox.Policy{}, srv)
	assert.Equal(t, []string{"api.github.com", "tools.example.com"}, got.EgressAllow)
	require.Len(t, got.Credentials, 1)
	assert.Equal(t, []string{"api.github.com"}, got.Credentials[0].Hosts)
}

// In a history eval nothing in the sandbox reaches the forge, so an engine
// whose API is served there could not answer: the skill runs on kōjō's agent
// with that reason, instead of starting a CLI that fails on the network.
// Any other session, and an engine on another host, run the CLI.
func TestHistoryEvalFallsBackFromAnEngineOnTheForge(t *testing.T) {
	sk := &skills.Skill{Meta: skills.Meta{Name: "change", Tools: []string{skills.ToolExec, skills.ToolWriteFile}}}
	choose := func(history bool, baseURL, clone string) engineChoice {
		e := &Engine{NamedCredentials: map[string]config.NamedCredential{"anthropic": {Value: "k"}}}
		r := &run{e: e, ses: &store.Session{Repo: "github/acme/api", Request: store.Request{Actor: store.Actor{ID: "ana", Trusted: true}}},
			st: &state{CloneURL: clone},
			snap: &config.Snapshot{Agents: config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
				Engines: map[string]config.EngineConfig{"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5", BaseURL: baseURL}}}}}
		if history {
			r.ses.Request.History = &store.HistoryRequest{}
		}
		return r.engineBefore(t.Context(), sk, true, func() bool { return false })
	}
	const clone = "https://github.com/acme/api.git"
	ch := choose(true, "https://models.github.com", clone)
	assert.Equal(t, "the engine's API host models.github.com is on the forge, which a history eval does not reach", ch.Fallback)
	assert.False(t, ch.cli())

	assert.Empty(t, choose(false, "https://models.github.com", clone).Fallback, "another session reaches it")
	assert.Empty(t, choose(true, "", clone).Fallback, "the provider's own host is not the forge's")
	assert.Empty(t, choose(true, "https://models.github.com", "https://gitlab.example.com/acme/api.git").Fallback, "another forge")
}
