package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
	builtin "github.com/xavidop/kojo/skills"
)

const commentedFactory = "# How far kōjō goes on its own in the API.\n\nmerge_policy:\n  mode: ask   # people want to look first\n"

const scheduleA = "schedules:\n  - name: A\n    cron: \"0 3 * * *\"\n    skill: daily-digest\n"

type factoryEnv struct {
	t     *testing.T
	ctx   context.Context
	store *memory.Store
	cfg   *config.Manager
	fake  *forgetest.Fake
	repo  forge.Repo
	id    string
	e     *core.Engine
	reg   *prometheus.Registry
}

func newFactoryEnv(t *testing.T, files map[string]string) *factoryEnv {
	return newFactoryEnvWith(t, files, nil)
}

// newFactoryEnvWith builds the engine with a forge wrapped by wrap.
func newFactoryEnvWith(t *testing.T, files map[string]string, wrap func(*forgetest.Fake) forge.Forge) *factoryEnv {
	t.Helper()
	ctx := context.Background()
	st := memory.New()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.NewManager(st, log)
	require.NoError(t, cfg.Load(ctx))
	boot := &config.Boot{Models: config.Models{Tiers: tiers()}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))

	fake := forgetest.New("github")
	all := map[string]string{"README.md": "api"}
	for p, c := range files {
		all[p] = c
	}
	repo := fake.AddRepo("acme/api", "", all)
	var fg forge.Forge = fake
	if wrap != nil {
		fg = wrap(fake)
	}
	forges := map[string]forge.Forge{"github": fg}
	resolver, err := skills.NewResolver(builtin.FS, cfg, func(name string) (skills.RepoReader, bool) {
		f, ok := forges[name]
		return f, ok
	})
	require.NoError(t, err)
	_, err = cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		repo.String(): {Enabled: true},
	}}, "test", "")
	require.NoError(t, err)
	reg := prometheus.NewRegistry()
	e := &core.Engine{Store: st, Config: cfg, Skills: resolver, Forges: forges, Log: log, Metrics: core.NewMetrics(reg)}
	return &factoryEnv{t: t, ctx: ctx, store: st, cfg: cfg, fake: fake, repo: repo, id: repo.String(), e: e, reg: reg}
}

// sync runs the push webhook of the default branch, as production does.
func (x *factoryEnv) sync() {
	x.t.Helper()
	require.NoError(x.t, x.e.HandleForgeEvent(x.ctx, x.fake, &forge.Event{Kind: forge.EventPush, Repo: x.repo, Ref: "refs/heads/main", Actor: "ana"}))
}

func (x *factoryEnv) scope() string { return store.RepoScope(x.id) }

func (x *factoryEnv) livePolicy() config.MergePolicy {
	x.t.Helper()
	rev, ok := x.cfg.Active(x.scope(), config.ObjMergePolicy)
	require.True(x.t, ok, "the scope has a merge policy")
	var mp config.MergePolicy
	require.NoError(x.t, json.Unmarshal(rev.Content, &mp))
	return mp
}

func (x *factoryEnv) propose(object string, content any, actor, message string) (*core.FactoryResult, error) {
	x.t.Helper()
	b, err := json.Marshal(content)
	require.NoError(x.t, err)
	return x.e.ProposeFactoryChange(x.ctx, core.FactoryProposal{Repo: x.id, Object: object, Content: b, Actor: actor, Message: message})
}

func (x *factoryEnv) calls(method string) []forgetest.Call {
	var out []forgetest.Call
	for _, c := range x.fake.Calls() {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func (x *factoryEnv) writes() int {
	return len(x.calls("CreateBranch")) + len(x.calls("CommitFiles")) + len(x.calls("OpenPR")) + len(x.calls("UpdatePR")) + len(x.calls("Comment"))
}

func (x *factoryEnv) proposals(want string) {
	x.t.Helper()
	assert.NoError(x.t, testutil.GatherAndCompare(x.reg, strings.NewReader(
		"# HELP kojo_config_proposals_total Edits of a repository's settings kept in .factory/ that became pull requests, by object and outcome.\n"+
			"# TYPE kojo_config_proposals_total counter\n"+want), "kojo_config_proposals_total"))
}

func (x *factoryEnv) pr(number int) *forge.PullRequest {
	x.t.Helper()
	pr, err := x.fake.GetPR(x.ctx, x.repo, number)
	require.NoError(x.t, err)
	return pr
}

func TestProposeMergePolicyOpensAPullRequestWithOneKey(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": commentedFactory})
	x.sync()
	before, _ := x.cfg.Active(x.scope(), config.ObjMergePolicy)
	require.True(t, strings.HasPrefix(before.Author, "git:"))

	mp := x.livePolicy()
	mp.ApprovalTimeout = config.Duration(45 * time.Minute)
	res, err := x.propose(config.ObjMergePolicy, mp, "ana@acme.test", "give people time, @platform")
	require.NoError(t, err)
	assert.True(t, res.GitManaged)
	assert.False(t, res.Updated)
	require.NotNil(t, res.PullRequest)
	pr := x.pr(res.PullRequest.Number)
	assert.True(t, strings.HasPrefix(pr.Head, core.BranchMergePolicy), pr.Head)
	assert.Equal(t, "main", pr.Base)
	assert.Equal(t, "Update the merge policy", pr.Title)
	assert.Equal(t, forgetest.DefaultBotLogin, pr.Author)
	assert.False(t, pr.Draft)
	assert.Equal(t, commentedFactory+"  approval_timeout: 45m\n", x.fake.Files(x.repo, pr.Head)[".factory/factory.yaml"])

	for _, s := range []string{"ana@acme.test", "give people time", "+approval_timeout: 45m", "Merging this applies it: kōjō reads `.factory/` on the push."} {
		assert.Contains(t, pr.Body, s)
	}
	assert.Contains(t, pr.Body, "@\u200bplatform", "a mention in the message is defused")
	assert.NotContains(t, pr.Body, "Fixes")
	assert.NotContains(t, pr.Body, "auto-merge")

	after, _ := x.cfg.Active(x.scope(), config.ObjMergePolicy)
	assert.Equal(t, before.ID, after.ID, "no revision is written")

	entries, err := x.store.ListAudit(x.ctx, store.AuditFilter{Action: "config.propose"})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "ana@acme.test", entries[0].Actor)
	assert.Equal(t, "repo:github/acme/api/settings/merge_policy", entries[0].Target)
	var detail map[string]any
	require.NoError(t, json.Unmarshal(entries[0].Detail, &detail))
	assert.Equal(t, pr.HTMLURL, detail["pull_request"])
	assert.Equal(t, false, detail["updated"])
	x.proposals(`kojo_config_proposals_total{object="settings/merge_policy",outcome="opened"} 1` + "\n")
}

func TestProposeAutoMergeSaysWhereItApplies(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": commentedFactory})
	x.sync()
	mp := x.livePolicy()
	mp.Mode = config.MergeAuto
	res, err := x.propose(config.ObjMergePolicy, mp, "ana@acme.test", "")
	require.NoError(t, err)
	assert.Contains(t, x.pr(res.PullRequest.Number).Body,
		"`mode: auto_merge` applies only where an admin allowed auto-merge for this repository; elsewhere kōjō asks first.")
}

func schedules(names ...string) config.Schedules {
	var out config.Schedules
	for _, n := range names {
		out.Schedules = append(out.Schedules, config.Schedule{Name: n, Cron: "0 3 * * *", Skill: "daily-digest"})
	}
	return out
}

func TestProposeTwiceAddsACommitToTheSamePullRequest(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/schedules.yaml": scheduleA})
	x.sync()
	first, err := x.propose(config.ObjSchedules, schedules("A", "B"), "ana@acme.test", "add B")
	require.NoError(t, err)
	second, err := x.propose(config.ObjSchedules, schedules("A", "B", "C"), "ben@acme.test", "and C")
	require.NoError(t, err)
	assert.Equal(t, first.PullRequest.Number, second.PullRequest.Number)
	assert.False(t, first.Updated)
	assert.True(t, second.Updated)

	pr := x.pr(first.PullRequest.Number)
	commits := 0
	for _, c := range x.calls("CommitFiles") {
		if c.Branch == pr.Head {
			commits++
		}
	}
	assert.Equal(t, 2, commits, "one pull request with two commits")
	got, err := skills.ParseSchedules([]byte(x.fake.Files(x.repo, pr.Head)[".factory/schedules.yaml"]))
	require.NoError(t, err)
	assert.Equal(t, schedules("A", "B", "C"), *got)

	comments := x.calls("Comment")
	require.Len(t, comments, 1)
	assert.Equal(t, pr.Number, comments[0].Number)
	assert.Contains(t, comments[0].Text, "ben@acme.test")
	assert.Contains(t, comments[0].Text, "+- name: C")
	assert.NotContains(t, comments[0].Text, "+- name: B", "the comment shows this step only")

	assert.Equal(t, 1, strings.Count(pr.Body, "<!-- kojo:config-change -->"))
	assert.Contains(t, pr.Body, "+- name: B")
	assert.Contains(t, pr.Body, "+- name: C")
	assert.Contains(t, pr.Body, "ana@acme.test", "the head of the description stays")
	x.proposals(`kojo_config_proposals_total{object="schedules",outcome="opened"} 1` + "\n" +
		`kojo_config_proposals_total{object="schedules",outcome="updated"} 1` + "\n")
}

func TestProposeAfterThePullRequestClosedOpensANewOne(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/schedules.yaml": scheduleA})
	x.sync()
	first, err := x.propose(config.ObjSchedules, schedules("A", "B"), "ana@acme.test", "")
	require.NoError(t, err)
	x.fake.ClosePR(x.repo, first.PullRequest.Number)

	second, err := x.propose(config.ObjSchedules, schedules("A", "C"), "ana@acme.test", "")
	require.NoError(t, err)
	assert.NotEqual(t, first.PullRequest.Number, second.PullRequest.Number)
	assert.False(t, second.Updated)
	assert.NotEqual(t, first.PullRequest.Head, second.PullRequest.Head)
	main, _ := x.fake.Branch(x.repo, "main")
	branches := x.calls("CreateBranch")
	require.Len(t, branches, 2)
	assert.Equal(t, main, branches[1].SHA, "the new branch starts at the default branch's head")
	_, ok := x.fake.Branch(x.repo, first.PullRequest.Head)
	assert.True(t, ok, "the closed pull request's branch is left alone")
	got, err := skills.ParseSchedules([]byte(x.fake.Files(x.repo, second.PullRequest.Head)[".factory/schedules.yaml"]))
	require.NoError(t, err)
	assert.Equal(t, schedules("A", "C"), *got, "built from the default branch, not the closed pull request")
}

func TestProposeInheritRemovesTheKeyAndSyncTakesItBack(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": commentedFactory})
	x.sync()
	res, err := x.propose(config.ObjMergePolicy, config.MergePolicy{Inherit: true}, "ana@acme.test", "")
	require.NoError(t, err)
	pr := x.pr(res.PullRequest.Number)
	assert.Equal(t, "# How far kōjō goes on its own in the API.\n\n", x.fake.Files(x.repo, pr.Head)[".factory/factory.yaml"])
	assert.Contains(t, pr.Body, "The `merge_policy` key is removed: the repository takes the org's merge policy.")

	require.NoError(t, x.fake.MergePR(x.ctx, x.repo, pr.Number, "squash", ""))
	x.sync()
	assert.Equal(t, x.cfg.Snapshot("").MergePolicy, x.cfg.Snapshot(x.id).MergePolicy)
	rev, ok := x.cfg.Active(x.scope(), config.ObjMergePolicy)
	require.True(t, ok)
	var got config.MergePolicy
	require.NoError(t, json.Unmarshal(rev.Content, &got))
	assert.True(t, got.Inherit)
	assert.True(t, strings.HasPrefix(rev.Author, "git:"))
}

func TestMergedProposalBecomesTheLiveObject(t *testing.T) {
	t.Run("merge policy", func(t *testing.T) {
		x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": commentedFactory})
		x.sync()
		mp := x.livePolicy()
		mp.MergeMethod = "rebase"
		mp.Risk.HighAbove = 0.8
		mp.Risk.SensitivePaths = []string{"infra/**"}
		res, err := x.propose(config.ObjMergePolicy, mp, "ana@acme.test", "")
		require.NoError(t, err)
		require.NoError(t, x.fake.MergePR(x.ctx, x.repo, res.PullRequest.Number, "squash", ""))
		x.sync()
		want, err := json.Marshal(skills.SyncedMergePolicy(mp, "write"))
		require.NoError(t, err)
		rev, _ := x.cfg.Active(x.scope(), config.ObjMergePolicy)
		assert.JSONEq(t, string(want), string(rev.Content))
	})
	t.Run("schedules", func(t *testing.T) {
		x := newFactoryEnv(t, map[string]string{".factory/schedules.yaml": scheduleA})
		x.sync()
		res, err := x.propose(config.ObjSchedules, schedules("B", "A"), "ana@acme.test", "")
		require.NoError(t, err)
		require.NoError(t, x.fake.MergePR(x.ctx, x.repo, res.PullRequest.Number, "squash", ""))
		x.sync()
		want, err := json.Marshal(schedules("B", "A"))
		require.NoError(t, err)
		rev, _ := x.cfg.Active(x.scope(), config.ObjSchedules)
		assert.JSONEq(t, string(want), string(rev.Content))
	})
}

func TestProposeRefusesATriggerOverride(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{
		".factory/factory.yaml":   commentedFactory,
		".factory/schedules.yaml": scheduleA,
	})
	x.sync()
	_, err := x.cfg.Put(x.ctx, x.scope(), config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk, TriggerPermission: "admin"}, "ana@acme.test", "")
	require.NoError(t, err)

	_, err = x.propose(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeDraftOnly}, "ana@acme.test", "")
	require.ErrorIs(t, err, core.ErrFactoryConflict)
	assert.Contains(t, err.Error(), "trigger_permission is admin")
	assert.Contains(t, err.Error(), "the org's is write")
	assert.Empty(t, x.calls("CreateBranch"))
	x.proposals(`kojo_config_proposals_total{object="settings/merge_policy",outcome="refused"} 1` + "\n")

	_, err = x.propose(config.ObjSchedules, schedules("A", "B"), "ana@acme.test", "")
	require.NoError(t, err, "a schedules proposal is not refused")
}

func TestProposeDropsTriggerPermission(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": commentedFactory})
	x.sync()
	mp := x.livePolicy()
	mp.TriggerPermission = "maintain"
	_, err := x.propose(config.ObjMergePolicy, mp, "ana@acme.test", "")
	require.ErrorIs(t, err, core.ErrFactoryConflict, "a change of trigger_permission alone is refused")
	assert.Contains(t, err.Error(), "set it in the org's merge policy")

	res, err := x.propose(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeDraftOnly, TriggerPermission: "maintain"}, "ana@acme.test", "")
	require.NoError(t, err)
	require.NotEmpty(t, res.Notes)
	assert.Contains(t, res.Notes[0], "trigger_permission is not written")
	assert.NotContains(t, x.fake.Files(x.repo, res.PullRequest.Head)[".factory/factory.yaml"], "trigger_permission")
}

func TestProposeRefusesAFileThatDoesNotParse(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": "merge_policy: [\n"})
	_, err := x.propose(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk}, "ana@acme.test", "")
	require.ErrorIs(t, err, core.ErrFactoryUnparsable)
	assert.Contains(t, err.Error(), "factory.yaml")
	assert.Zero(t, x.writes())
}

func TestProposeRefusesABrokenFileOnThePullRequestBranch(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/schedules.yaml": scheduleA})
	x.sync()
	res, err := x.propose(config.ObjSchedules, schedules("A", "B"), "ana@acme.test", "")
	require.NoError(t, err)
	x.fake.SeedCommit(x.repo, res.PullRequest.Head, "oops", []forge.FileChange{{Path: ".factory/schedules.yaml", Content: []byte("schedules: [\n")}})
	x.fake.ResetCalls()

	_, err = x.propose(config.ObjSchedules, schedules("A", "B", "C"), "ana@acme.test", "")
	require.ErrorIs(t, err, core.ErrFactoryUnparsable)
	assert.Contains(t, err.Error(), fmt.Sprintf("#%d", res.PullRequest.Number))
	assert.Zero(t, x.writes())
}

func TestNotGitManaged(t *testing.T) {
	for _, tc := range []struct {
		name, repo, object string
		files              map[string]string
	}{
		{"no .factory", "github/acme/api", config.ObjMergePolicy, nil},
		{"factory.yaml without merge_policy", "github/acme/api", config.ObjMergePolicy, map[string]string{".factory/factory.yaml": "# nothing yet\n"}},
		{"no schedules.yaml", "github/acme/api", config.ObjSchedules, map[string]string{".factory/factory.yaml": commentedFactory}},
		{"forge not configured", "gitlab/acme/api", config.ObjSchedules, nil},
		{"repository not on the forge", "github/acme/nope", config.ObjSchedules, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newFactoryEnv(t, tc.files)
			content := `{"mode":"ask"}`
			if tc.object == config.ObjSchedules {
				content = `{"schedules":[]}`
			}
			res, err := x.e.ProposeFactoryChange(x.ctx, core.FactoryProposal{Repo: tc.repo, Object: tc.object, Content: json.RawMessage(content), Actor: "ana@acme.test"})
			require.NoError(t, err)
			assert.False(t, res.GitManaged)
			assert.Zero(t, x.writes())
		})
	}
}

func TestProposeWhenTheForgeFails(t *testing.T) {
	t.Run("GetRepo", func(t *testing.T) {
		x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": commentedFactory})
		x.fake.SetError("GetRepo", errors.New("upstream 502 body"))
		_, err := x.propose(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk}, "ana@acme.test", "")
		require.ErrorIs(t, err, core.ErrFactoryUnavailable)
		assert.NotContains(t, err.Error(), "upstream 502 body")
		_, had := x.cfg.Active(x.scope(), config.ObjMergePolicy)
		assert.False(t, had, "no revision is written")
	})
	t.Run("GetFile", func(t *testing.T) {
		x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": commentedFactory})
		x.fake.SetError("GetFile", errors.New("upstream 502 body"))
		_, err := x.propose(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk}, "ana@acme.test", "")
		require.ErrorIs(t, err, core.ErrFactoryUnavailable)
		assert.NotContains(t, err.Error(), "upstream 502 body")
		assert.Zero(t, x.writes())
	})
	t.Run("ListPullRequests", func(t *testing.T) {
		x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": commentedFactory})
		x.fake.SetError("ListPullRequests", errors.New("rate limited"))
		_, err := x.propose(config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeDraftOnly}, "ana@acme.test", "")
		require.ErrorIs(t, err, core.ErrFactoryUnavailable)
		assert.Zero(t, x.writes())
	})
}

// movingForge moves a branch, as a person pushing would, right before each
// of its next n CommitFiles.
type movingForge struct {
	*forgetest.Fake
	mu    sync.Mutex
	n     int
	moved string
}

func (m *movingForge) CommitFiles(ctx context.Context, repo forge.Repo, branch, message string, changes []forge.FileChange) (string, error) {
	m.mu.Lock()
	if m.n > 0 {
		m.n--
		m.moved = m.SeedCommit(repo, branch, "a person's commit", []forge.FileChange{{Path: "README.md", Content: []byte("moved " + fmt.Sprint(m.n))}})
	}
	m.mu.Unlock()
	return m.Fake.CommitFiles(ctx, repo, branch, message, changes)
}

func TestProposeRetriesOnceWhenTheBranchMoves(t *testing.T) {
	var mf *movingForge
	x := newFactoryEnvWith(t, map[string]string{".factory/schedules.yaml": scheduleA}, func(f *forgetest.Fake) forge.Forge {
		mf = &movingForge{Fake: f}
		return mf
	})
	x.sync()
	first, err := x.propose(config.ObjSchedules, schedules("A", "B"), "ana@acme.test", "")
	require.NoError(t, err)
	head := first.PullRequest.Head

	mf.n = 1
	res, err := x.propose(config.ObjSchedules, schedules("A", "B", "C"), "ana@acme.test", "")
	require.NoError(t, err)
	assert.True(t, res.Updated)
	files := x.fake.Files(x.repo, head)
	assert.Equal(t, "moved 0", files["README.md"], "the person's commit is kept")
	assert.Contains(t, files[".factory/schedules.yaml"], "name: C")

	mf.n = 2
	_, err = x.propose(config.ObjSchedules, schedules("A", "B", "C", "D"), "ana@acme.test", "")
	require.ErrorIs(t, err, core.ErrFactoryConflict)
	assert.Contains(t, err.Error(), "moved")
	sha, _ := x.fake.Branch(x.repo, head)
	assert.Equal(t, mf.moved, sha, "the branch is the person's commit")
}

func TestProposeDryRunWritesNothing(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/schedules.yaml": scheduleA})
	x.sync()
	b, _ := json.Marshal(schedules("A", "B"))
	res, err := x.e.ProposeFactoryChange(x.ctx, core.FactoryProposal{Repo: x.id, Object: config.ObjSchedules, Content: b, Actor: "ana@acme.test", DryRun: true})
	require.NoError(t, err)
	assert.True(t, res.GitManaged)
	assert.Nil(t, res.PullRequest)
	assert.Zero(t, x.writes())
	entries, err := x.store.ListAudit(x.ctx, store.AuditFilter{Action: "config.propose"})
	require.NoError(t, err)
	assert.Empty(t, entries)
	x.proposals("")
}

func TestProposeUnchanged(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": commentedFactory, ".factory/schedules.yaml": scheduleA})
	x.sync()
	res, err := x.propose(config.ObjMergePolicy, x.livePolicy(), "ana@acme.test", "")
	require.NoError(t, err)
	assert.True(t, res.GitManaged)
	assert.True(t, res.Unchanged)
	res, err = x.propose(config.ObjSchedules, schedules("A"), "ana@acme.test", "")
	require.NoError(t, err)
	assert.True(t, res.Unchanged)
	assert.Zero(t, x.writes())
}

func TestProposeRefusesInvalidContent(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/factory.yaml": commentedFactory})
	_, err := x.e.ProposeFactoryChange(x.ctx, core.FactoryProposal{Repo: x.id, Object: config.ObjMergePolicy, Content: json.RawMessage(`{"mode":"sometimes"}`)})
	require.ErrorIs(t, err, core.ErrRejected)
	_, err = x.e.ProposeFactoryChange(x.ctx, core.FactoryProposal{Repo: x.id, Object: config.ObjEgress, Content: json.RawMessage(`{}`)})
	require.ErrorIs(t, err, core.ErrRejected, "only the merge policy and schedules")
	assert.Empty(t, x.fake.Calls())
}

func TestFactoryStateSeesTheProposalAtOnce(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/schedules.yaml": scheduleA})
	x.sync()
	now := time.Now()
	x.e.SetClock(func() time.Time { return now })

	st, err := x.e.FactoryState(x.ctx, x.id, config.ObjSchedules)
	require.NoError(t, err)
	assert.True(t, st.GitManaged)
	assert.Nil(t, st.Pending)

	res, err := x.propose(config.ObjSchedules, schedules("A", "B"), "ana@acme.test", "")
	require.NoError(t, err)
	st, err = x.e.FactoryState(x.ctx, x.id, config.ObjSchedules)
	require.NoError(t, err)
	require.NotNil(t, st.Pending, "the proposal is seen without waiting for the cache")
	assert.Equal(t, res.PullRequest.Number, st.Pending.Number)
	assert.Equal(t, res.PullRequest.HTMLURL, st.Pending.URL)
	want, _ := json.Marshal(schedules("A", "B"))
	assert.JSONEq(t, string(want), string(st.Pending.Content))

	st, err = x.e.FactoryState(x.ctx, x.id, config.ObjMergePolicy)
	require.NoError(t, err)
	assert.False(t, st.GitManaged)

	x.fake.ClosePR(x.repo, res.PullRequest.Number)
	now = now.Add(61 * time.Second)
	st, err = x.e.FactoryState(x.ctx, x.id, config.ObjSchedules)
	require.NoError(t, err)
	assert.Nil(t, st.Pending)
}

func TestPendingIsOnlyKojosPullRequest(t *testing.T) {
	x := newFactoryEnv(t, map[string]string{".factory/schedules.yaml": scheduleA})
	x.sync()
	alice := x.fake.SeedCommit(x.repo, core.BranchSchedules+"x", "mine", []forge.FileChange{{Path: ".factory/schedules.yaml", Content: []byte("schedules: [\n")}})
	n := x.fake.AddPR(x.repo, forge.PullRequest{Title: "mine", Head: core.BranchSchedules + "x", Author: "alice"})

	res, err := x.propose(config.ObjSchedules, schedules("A", "B"), "ana@acme.test", "")
	require.NoError(t, err)
	assert.NotEqual(t, n, res.PullRequest.Number)
	assert.False(t, res.Updated)
	sha, _ := x.fake.Branch(x.repo, core.BranchSchedules+"x")
	assert.Equal(t, alice, sha, "alice's branch is untouched")
}
