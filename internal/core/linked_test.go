package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
)

const (
	apiID    = "forgejo/acme/api"
	webID    = "forgejo/acme/web"
	sdkID    = "forgejo/acme/sdk"
	secretID = "forgejo/acme/secret"
)

// linkedFixture is one product in four repositories on one forge, each with
// a git directory to clone from. ana may write to api and web and only read
// sdk; secret is private.
type linkedFixture struct {
	f                     *refForge
	api, web, sdk, secret forge.Repo
	issue                 int
}

func newLinkedFixture(t *testing.T) *linkedFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed: the linked repository tests did not run")
	}
	fake := forgetest.New("forgejo")
	lf := &linkedFixture{f: &refForge{Fake: fake, clones: map[string]string{}}}
	files := map[string]map[string]string{
		// A repository cannot link itself to others from its own files.
		"acme/api":    {"api.sh": "route() { echo /items; }\n", ".factory/factory.yaml": "linked: [forgejo/acme/secret]\n"},
		"acme/web":    {"page.sh": "show() { echo items; }\n", "test.sh": "sh page.sh\n"},
		"acme/sdk":    {"lib.sh": "get() { echo items; }\n"},
		"acme/secret": {"key.txt": "s3cret\n"},
	}
	repos := map[string]*forge.Repo{"acme/api": &lf.api, "acme/web": &lf.web, "acme/sdk": &lf.sdk, "acme/secret": &lf.secret}
	for path, fs := range files {
		*repos[path] = fake.AddRepo(path, "main", fs)
		dir := t.TempDir()
		writeFiles(t, dir, fs)
		git(t, dir, "init", "-q", "-b", "main")
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-q", "-m", "init")
		lf.f.clones[path] = dir
	}
	fake.SetPrivate(lf.secret, true)
	for _, r := range []forge.Repo{lf.api, lf.web, lf.secret} {
		fake.SetPermission(r, "ana", forge.PermissionWrite)
	}
	fake.SetPermission(lf.sdk, "ana", forge.PermissionRead)
	lf.issue = fake.AddIssue(lf.api, forge.Issue{Title: "List new items", Body: "The API and the page.", Author: "ana"})
	return lf
}

const changeSkill = `---
name: change
description: Change the product.
model_tier: strong
tools: [read_file, write_file, edit_file, list_files, search, exec, git_diff]
---

Change what the task asks.
`

func (lf *linkedFixture) harness(t *testing.T, recordings, goals string, repos map[string]config.RepoEntry) *harness {
	t.Helper()
	h := newHarness(t, recordings, map[string]forge.Forge{"forgejo": lf.f}, nil)
	h.putSkill("change", map[string]string{"SKILL.md": changeSkill, "goals.yaml": goals})
	if repos == nil {
		repos = map[string]config.RepoEntry{apiID: {Enabled: true, Linked: []string{webID, sdkID}},
			webID: {Enabled: true}, sdkID: {Enabled: true}, secretID: {Enabled: true}}
	}
	putRepos(t, h, repos)
	return h
}

// mention is ana asking on the API's issue, as intake would queue it.
func (lf *linkedFixture) mention(t *testing.T, h *harness, actor string, trusted bool, inputs map[string]string) *store.Session {
	t.Helper()
	ses, err := h.engine.Submit(context.Background(), store.Request{Surface: "forgejo", Kind: store.KindMention, Repo: apiID,
		Number: lf.issue, Skill: "change", Text: "list new items in the API and on the page", Inputs: inputs,
		Actor: store.Actor{ID: actor, Trusted: trusted}})
	require.NoError(t, err)
	return ses
}

func forgeCalls(f *refForge, method string, repo forge.Repo) []forgetest.Call {
	var out []forgetest.Call
	for _, c := range calls2(f, method) {
		if c.Repo == repo {
			out = append(out, c)
		}
	}
	return out
}

// toolResults are what each call of a tool returned: its output, or the
// error the model was given.
func toolResults(h *harness, sessionID, tool string) []string {
	var out []string
	for _, s := range h.steps(sessionID) {
		if (s.Kind == store.StepTool || s.Kind == store.StepExec) && s.Name == tool {
			out = append(out, string(s.Output)+s.Error)
		}
	}
	return out
}

func stepNames(h *harness, sessionID string) []string {
	var out []string
	for _, s := range h.steps(sessionID) {
		out = append(out, s.Name)
	}
	return out
}

func auditOf(t *testing.T, h *harness, sessionID, action string) []store.AuditEntry {
	t.Helper()
	list, err := h.store.ListAudit(context.Background(), store.AuditFilter{SessionID: sessionID})
	require.NoError(t, err)
	var out []store.AuditEntry
	for _, a := range list {
		if a.Action == action {
			out = append(out, a)
		}
	}
	return out
}

const spanRecordings = `
- purpose: subagent:change
  turns:
    - tool_calls:
        - { name: write_file, input: { path: api.sh, content: "route() { echo /items; }\nfresh() { echo /items/new; }\n" } }
        - { name: edit_file, input: { path: .kojo/linked/web/page.sh, old_string: "echo items", new_string: "echo new items" } }
        - { name: write_file, input: { path: .kojo/linked/sdk/lib.sh, content: "get() { echo new; }\n" } }
        - { name: write_file, input: { path: .kojo/linked/web/.git/config, content: "x" } }
        - { name: list_files, input: { dir: .kojo/linked/web } }
        - { name: search, input: { pattern: "new items", path: .kojo/linked/web } }
        - { name: exec, input: { command: "echo \"linked: $KOJO_LINKED\"" } }
        - { name: git_diff, input: {} }
    - text: "Added the route and the page that lists it."
`

const spanGoals = `max_attempts: 1
checks:
  - name: the page shows new items
    run: test -n "$KOJO_LINKED" && grep -q "new items" .kojo/linked/web/page.sh
constraints:
  required_paths: ["page.sh"]
`

// One session changes the API and its web client: each repository gets its
// own branch, commit and pull request, and each pull request names the
// other. The read-only SDK is refused, and a repository's own factory.yaml
// links nothing.
func TestAChangeAcrossLinkedRepositoriesOpensOnePullRequestPerRepository(t *testing.T) {
	lf := newLinkedFixture(t)
	h := lf.harness(t, spanRecordings, spanGoals, nil)
	ctx := context.Background()
	ses := lf.mention(t, h, "ana", true, nil)
	h.drain()

	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	require.NotNil(t, got.Result)
	assert.Equal(t, "draft_pr_opened", got.Result.Outcome)
	assert.True(t, got.Result.Passed, got.Result.Report)

	// What the subagent's tools did.
	writes := toolResults(h, ses.ID, "write_file")
	require.Len(t, writes, 3)
	assert.Contains(t, writes[1], "read-only in this session", "sdk: ana may only read it")
	assert.Contains(t, writes[2], "off limits", "a linked repository's .git is not written")
	lists := toolOutputs(h, ses.ID, "list_files")
	require.Len(t, lists, 1)
	assert.Contains(t, lists[0], `".kojo/linked/web/page.sh"`, "a linked repository is listed by its own git")
	searches := toolOutputs(h, ses.ID, "search")
	require.Len(t, searches, 1)
	assert.Contains(t, searches[0], ".kojo/linked/web/page.sh:1:show() { echo new items; }")
	execs := toolOutputs(h, ses.ID, "exec")
	require.Len(t, execs, 1)
	assert.Contains(t, execs[0], "linked: web=.kojo/linked/web sdk=.kojo/linked/sdk", "the directories travel as environment")
	diffs := toolOutputs(h, ses.ID, "git_diff")
	require.Len(t, diffs, 1)
	assert.Contains(t, diffs[0], ".kojo/linked/web/page.sh")
	assert.Contains(t, diffs[0], "b/.kojo/linked/web/page.sh", "a linked repository's patch names its paths as the workspace does")
	assert.Equal(t, []string{"api.sh", ".kojo/linked/web/page.sh"}, changedFiles(t, h, ses.ID))

	// One branch, one commit and one pull request per repository, with the
	// paths of that repository.
	for _, repo := range []forge.Repo{lf.api, lf.web} {
		require.Len(t, forgeCalls(lf.f, "CreateBranch", repo), 1, repo.Path)
	}
	apiCommit, webCommit := forgeCalls(lf.f, "CommitFiles", lf.api), forgeCalls(lf.f, "CommitFiles", lf.web)
	require.Len(t, apiCommit, 1)
	require.Len(t, webCommit, 1)
	require.Len(t, apiCommit[0].Changes, 1)
	assert.Equal(t, "api.sh", apiCommit[0].Changes[0].Path)
	require.Len(t, webCommit[0].Changes, 1)
	assert.Equal(t, "page.sh", webCommit[0].Changes[0].Path, "a linked repository's paths are its own")
	assert.Contains(t, string(webCommit[0].Changes[0].Content), "echo new items")
	assert.Equal(t, apiCommit[0].Branch, webCommit[0].Branch, "the same branch name in every repository")
	for _, repo := range []forge.Repo{lf.sdk, lf.secret} {
		assert.Empty(t, forgeCalls(lf.f, "CreateBranch", repo), "nothing is pushed to %s", repo.Path)
	}

	apiPR, webPR := forgeCalls(lf.f, "OpenPR", lf.api), forgeCalls(lf.f, "OpenPR", lf.web)
	require.Len(t, apiPR, 1)
	require.Len(t, webPR, 1)
	apiURL, webURL := "https://forgejo.test/acme/api/pull/2", "https://forgejo.test/acme/web/pull/1"
	assert.True(t, apiPR[0].PR.Draft)
	assert.True(t, webPR[0].PR.Draft, "one decision for every pull request of the change")
	assert.Contains(t, apiPR[0].PR.Body, "## Part of a change across 2 repositories")
	assert.Contains(t, apiPR[0].PR.Body, "- `"+apiID+"`: this pull request")
	opensLater := "branch `" + apiCommit[0].Branch + "`, whose pull request is opened after this one"
	assert.Contains(t, apiPR[0].PR.Body, "- `"+webID+"`: "+opensLater)
	assert.Contains(t, apiPR[0].PR.Body, "Refs #1", "no one pull request of the change closes the issue")
	assert.NotContains(t, apiPR[0].PR.Body, "Fixes")
	assert.Contains(t, webPR[0].PR.Body, "- `"+apiID+"`: #2 — "+apiURL, "the pull request opened second links the first")
	assert.Contains(t, webPR[0].PR.Body, "Refs acme/api#1", "an issue of another repository is referred to, never closed")
	assert.NotContains(t, webPR[0].PR.Body, "Fixes")
	assert.Contains(t, strings.Join(got.Result.Risk.Reasons, "\n"), "spans 2 repositories")

	// Once both are open, the first one's description is written again
	// with the second's link, and nothing else in it changes. Neither pull
	// request gets a comment; the answer on the issue names both.
	updates := forgeCalls(lf.f, "UpdatePR", lf.api)
	require.Len(t, updates, 1)
	assert.Equal(t, 2, updates[0].Number)
	assert.Empty(t, updates[0].PR.Title, "the title stays")
	assert.Equal(t, strings.Replace(apiPR[0].PR.Body, opensLater, "#1 — "+webURL, 1), updates[0].PR.Body)
	assert.Contains(t, updates[0].PR.Body, "- `"+apiID+"`: this pull request")
	assert.Contains(t, updates[0].PR.Body, "- `"+webID+"`: #1 — "+webURL)
	apiNow, err := lf.f.GetPR(ctx, lf.api, 2)
	require.NoError(t, err)
	assert.Equal(t, updates[0].PR.Body, apiNow.Body)
	assert.True(t, apiNow.Draft, "still a draft")
	assert.Empty(t, forgeCalls(lf.f, "UpdatePR", lf.web), "the last one opened links them all already")
	apiComments := forgeCalls(lf.f, "Comment", lf.api)
	require.Len(t, apiComments, 1)
	assert.Equal(t, lf.issue, apiComments[0].Number, "no comment on the pull request")
	assert.Contains(t, apiComments[0].Text, "Draft pull requests:\n- "+apiID+": "+apiURL+"\n- "+webID+": "+webURL)
	assert.Empty(t, forgeCalls(lf.f, "Comment", lf.web))

	// The result keeps the primary pull request and lists all of them; the
	// store records each, for reviews and merge rates.
	assert.Equal(t, apiURL, got.Result.PRURL)
	assert.Equal(t, 2, got.Result.PRNumber)
	assert.Equal(t, []store.PullRequestLink{
		{Repo: apiID, Number: 2, URL: apiURL, Branch: apiCommit[0].Branch, Draft: true},
		{Repo: webID, Number: 1, URL: webURL, Branch: apiCommit[0].Branch, Draft: true}}, got.Result.PullRequests)
	for _, want := range []struct {
		repo   string
		number int
	}{{apiID, 2}, {webID, 1}} {
		pr, err := h.store.GetPullRequest(ctx, want.repo, want.number)
		require.NoError(t, err, want.repo)
		assert.Equal(t, ses.ID, pr.SessionID)
		assert.Equal(t, "change", pr.Skill)
	}

	// Cloned: web and sdk; secret was named only by the repository's own
	// factory.yaml, which cannot link anything.
	names := stepNames(h, ses.ID)
	assert.Contains(t, names, "clone linked web")
	assert.Contains(t, names, "clone linked sdk")
	assert.NotContains(t, names, "clone linked secret")
	attach := auditOf(t, h, ses.ID, "linked.attach")
	require.Len(t, attach, 2)
	var sdk struct {
		Writable bool   `json:"writable"`
		ReadOnly string `json:"read_only"`
	}
	for _, a := range attach {
		if a.Target == sdkID {
			require.NoError(t, json.Unmarshal(a.Detail, &sdk))
		}
	}
	assert.False(t, sdk.Writable)
	assert.Contains(t, sdk.ReadOnly, `permission on it is "read"`)

	// A linked repository's clone credential is its own, and only while it
	// is cloned; a name the session does not have gets none.
	resolve := h.engine.Credentials()
	lf.f.creds = nil
	_, err = resolve.Resolve(core.WithLinked(ctx, "web"), ses.ID, sandbox.CredentialRef{Name: "forgejo"})
	require.NoError(t, err)
	_, err = resolve.Resolve(ctx, ses.ID, sandbox.CredentialRef{Name: "forgejo"})
	require.NoError(t, err)
	assert.Equal(t, []string{"acme/web", "acme/api"}, lf.f.creds)
	_, err = resolve.Resolve(core.WithLinked(ctx, "secret"), ses.ID, sandbox.CredentialRef{Name: "forgejo"})
	require.Error(t, err)

	// The sandbox's policy was each linked repository's during its clone,
	// and the skill's again before the subagent ran.
	policies := h.driver.Policies()
	require.GreaterOrEqual(t, len(policies), 4)
	assert.Equal(t, policies[1].Policy, policies[len(policies)-1].Policy)
}

const readOnlyRecordings = `
- purpose: subagent:change
  turns:
    - tool_calls:
        - { name: write_file, input: { path: api.sh, content: "route() { echo /items/new; }\n" } }
        - { name: exec, input: { command: "echo 'get() { echo new; }' > .kojo/linked/sdk/lib.sh" } }
    - text: "Changed the API and the SDK."
`

// When the forge does not let the first pull request's description be
// written again, a comment on it carries the links instead, and the failed
// edit is a failed step of a session that still succeeds.
func TestLinksGoInACommentWhenADescriptionCannotBeEdited(t *testing.T) {
	lf := newLinkedFixture(t)
	lf.f.SetError("UpdatePR", errors.New("validation failed: body is too long"))
	h := lf.harness(t, spanRecordings, spanGoals, nil)
	ses := lf.mention(t, h, "ana", true, nil)
	h.drain()

	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	apiURL, webURL := "https://forgejo.test/acme/api/pull/2", "https://forgejo.test/acme/web/pull/1"
	assert.Empty(t, calls2(lf.f, "UpdatePR"))
	apiComments := forgeCalls(lf.f, "Comment", lf.api)
	require.Len(t, apiComments, 2)
	assert.Equal(t, 2, apiComments[0].Number, "on the pull request whose description names a branch")
	assert.Contains(t, apiComments[0].Text, "part of a change across 2 repositories")
	assert.Contains(t, apiComments[0].Text, "- "+apiID+": "+apiURL+" (this one)\n- "+webID+": "+webURL+"\n")
	assert.Equal(t, lf.issue, apiComments[1].Number, "and the answer on the issue")
	assert.Empty(t, forgeCalls(lf.f, "Comment", lf.web), "the last one opened links them all already")

	var update []store.Step
	for _, s := range h.steps(ses.ID) {
		if s.Name == "update pull request" {
			update = append(update, s)
		}
	}
	require.Len(t, update, 1)
	assert.Contains(t, update[0].Error, "body is too long")
}

// A linked repository the requester may only read is cloned read-only: a
// change made there behind the file tools' back fails the goal and is never
// published.
func TestAChangeInAReadOnlyLinkedRepositoryFailsTheGoal(t *testing.T) {
	lf := newLinkedFixture(t)
	h := lf.harness(t, readOnlyRecordings, "max_attempts: 1\n", nil)
	ses := lf.mention(t, h, "ana", true, nil)
	h.drain()

	got := h.session(ses.ID)
	assert.Equal(t, store.SessionFailed, got.Status)
	require.NotNil(t, got.Result)
	assert.False(t, got.Result.Passed)
	assert.Equal(t, "failed_with_report", got.Result.Outcome)
	assert.Contains(t, got.Result.Report, "the linked repository sdk is read-only in this session")
	assert.Contains(t, got.Result.Report, ".kojo/linked/sdk/lib.sh")

	// The API's work is still delivered, as a draft with the report;
	// nothing reaches the SDK.
	require.Len(t, forgeCalls(lf.f, "OpenPR", lf.api), 1)
	assert.True(t, forgeCalls(lf.f, "OpenPR", lf.api)[0].PR.Draft)
	assert.Empty(t, forgeCalls(lf.f, "CreateBranch", lf.sdk))
	assert.Empty(t, forgeCalls(lf.f, "CommitFiles", lf.sdk))
	assert.Len(t, got.Result.PullRequests, 1)
}

const lookSkill = `---
name: change
description: Look at the product and report.
model_tier: fast
tools: [read_file, list_files, exec]
---

Report what you find.
`

const untrustedRecordings = `
- purpose: subagent:change
  turns:
    - tool_calls:
        - { name: exec, input: { command: "echo pwned >> .kojo/linked/web/page.sh" } }
    - text: "Looked."
`

// A request from someone who may not trigger write actions gets every
// linked repository read-only: what it changes there fails and is never
// published, and it may not name one itself.
func TestAnUntrustedRequestGetsNoWritableLinkedRepository(t *testing.T) {
	lf := newLinkedFixture(t)
	h := lf.harness(t, untrustedRecordings, "max_attempts: 1\nconstraints:\n  no_changes: true\n", nil)
	h.putSkill("change", map[string]string{"SKILL.md": lookSkill, "goals.yaml": "max_attempts: 1\nconstraints:\n  no_changes: true\n"})
	lf.f.SetPermission(lf.web, "mallory", forge.PermissionWrite) // even with write on web itself

	_, err := h.engine.Submit(context.Background(), store.Request{Surface: "forgejo", Kind: "issue_opened", Repo: apiID, Skill: "change",
		Text: "x", Inputs: map[string]string{"linked.web": webID}, Actor: store.Actor{ID: "mallory"}})
	require.ErrorIs(t, err, core.ErrRejected)
	assert.Contains(t, err.Error(), "not allowed to name a linked repository")

	ses := lf.mention(t, h, "mallory", false, nil)
	h.drain()
	got := h.session(ses.ID)
	require.NotNil(t, got.Result)
	assert.False(t, got.Result.Passed)
	assert.Contains(t, got.Result.Report, "the linked repository web is read-only in this session (the request does not come from someone who may trigger write actions)")
	for _, a := range auditOf(t, h, ses.ID, "linked.attach") {
		assert.Contains(t, string(a.Detail), `"writable":false`, a.Target)
	}
	assert.Empty(t, calls2(lf.f, "CreateBranch"))
	assert.Empty(t, calls2(lf.f, "OpenPR"))
}

// Constraints judge a change across repositories as a whole.
func TestConstraintsSumAcrossRepositories(t *testing.T) {
	own := []core.ChangedFile{{Path: "api.sh", Status: "M", Added: 2, Removed: 1}}
	web := core.LinkedChange{Name: "web", Repo: webID, Writable: true, Files: []core.ChangedFile{
		{Path: "page.sh", Status: "M", Added: 2}, {Path: "test/page_test.sh", Status: "A", Added: 1}}}

	fails := core.ConstraintFailures(skills.Constraints{MaxChangedLines: 5}, own, []core.LinkedChange{web}, nil)
	require.Len(t, fails, 1)
	assert.Contains(t, fails[0], "the change is 6 lines (5 added, 1 removed); the limit is 5", "lines are summed over every repository")
	assert.Empty(t, core.ConstraintFailures(skills.Constraints{MaxChangedLines: 6}, own, []core.LinkedChange{web}, nil))

	// Patterns match a file by its path in its repository, or by its path
	// in the workspace, which is how a recorded value names one.
	fails = core.ConstraintFailures(skills.Constraints{ForbiddenPaths: []string{"page.sh", "${REPRO_TEST}"}}, own, []core.LinkedChange{web},
		map[string]string{"REPRO_TEST": ".kojo/linked/web/test/page_test.sh"})
	require.Len(t, fails, 2)
	assert.Contains(t, fails[0], ".kojo/linked/web/page.sh must not be changed (forbidden by page.sh)")
	assert.Contains(t, fails[1], ".kojo/linked/web/test/page_test.sh must not be changed (forbidden by ${REPRO_TEST})")
	assert.Empty(t, core.ConstraintFailures(skills.Constraints{RequiredPaths: []string{"test/**"}}, own, []core.LinkedChange{web}, nil),
		"a required path changed in a linked repository counts")
	fails = core.ConstraintFailures(skills.Constraints{RequiredPaths: []string{"docs/**"}}, own, []core.LinkedChange{web}, nil)
	require.Len(t, fails, 1)

	fails = core.ConstraintFailures(skills.Constraints{NoChanges: true}, nil, []core.LinkedChange{web}, nil)
	require.Len(t, fails, 1)
	assert.Contains(t, fails[0], ".kojo/linked/web/page.sh", "no_changes covers the linked repositories")

	// A read-only repository that changed fails, whatever the skill allows.
	web.Writable = false
	fails = core.ConstraintFailures(skills.Constraints{}, own, []core.LinkedChange{web}, nil)
	require.Len(t, fails, 1)
	assert.Contains(t, fails[0], "the linked repository web is read-only in this session")
}

// A change beyond the session's own repository is a risk of its own and is
// never merged by kōjō, whatever the policy says.
func TestNoAutoMergeAcrossRepositories(t *testing.T) {
	policy := config.MergePolicy{Mode: config.MergeAuto, Risk: config.RiskPolicy{LowBelow: 0.7, HighAbove: 0.95}}
	prot := &forge.Protection{Protected: true, RequiredChecks: []string{"ci"}}
	own := []core.ChangedFile{{Path: "api.sh", Status: "M", Added: 1}, {Path: "api_test.sh", Status: "M", Added: 1}}
	web := core.LinkedChange{Name: "web", Repo: webID, Writable: true, Files: []core.ChangedFile{{Path: "README.md", Status: "M", Added: 1}}}

	action, _ := core.DecideAcross(policy, own, nil, true, true, prot)
	assert.Equal(t, "auto_merge", action, "the same change in one repository is merged")

	risk := core.RiskAcross(policy, own, []core.LinkedChange{web}, true)
	assert.InDelta(t, 0.5, risk.Score, 1e-9)
	assert.Contains(t, risk.Reasons, "the change spans 2 repositories, and merges cannot be made atomic across repositories: kōjō does not merge it")
	action, reason := core.DecideAcross(policy, own, []core.LinkedChange{web}, true, true, prot)
	assert.Equal(t, "ready_pr", action)
	assert.Contains(t, reason, "merges cannot be made atomic")

	// A medium risk asks for a merge approval in one repository; across
	// two, nothing is merged and nobody is asked to.
	policy.Risk = config.RiskPolicy{}
	action, _ = core.DecideAcross(policy, own, nil, true, true, prot)
	assert.Equal(t, "auto_merge", action)
	action, _ = core.DecideAcross(policy, own, []core.LinkedChange{web}, true, true, prot)
	assert.Equal(t, "ready_pr", action)

	// A change in a linked repository alone is not merged either.
	risk = core.RiskAcross(policy, nil, []core.LinkedChange{web}, true)
	assert.Contains(t, strings.Join(risk.Reasons, "\n"), "the change is in the linked repository "+webID)
	policy.Risk = config.RiskPolicy{LowBelow: 0.7}
	action, _ = core.DecideAcross(policy, nil, []core.LinkedChange{web}, true, true, prot)
	assert.Equal(t, "ready_pr", action)

	// Sensitive paths are matched as each repository has them.
	risk = core.RiskAcross(config.MergePolicy{}, own, []core.LinkedChange{{Name: "web", Repo: webID, Writable: true,
		Files: []core.ChangedFile{{Path: ".github/workflows/ci.yml", Status: "M", Added: 1}}}}, true)
	assert.Contains(t, strings.Join(risk.Reasons, "\n"), ".github/workflows/ci.yml (in "+webID+")")
	assert.Equal(t, "high", risk.Level)
}

// The whole flow with an auto-merge policy: both pull requests are opened
// ready for review and neither is merged.
func TestAChangeAcrossRepositoriesIsNotMerged(t *testing.T) {
	lf := newLinkedFixture(t)
	h := lf.harness(t, spanRecordings, spanGoals, map[string]config.RepoEntry{
		apiID: {Enabled: true, AllowAutoMerge: true, Linked: []string{webID}}, webID: {Enabled: true, AllowAutoMerge: true}})
	ctx := context.Background()
	for _, scope := range []string{store.RepoScope(apiID), store.RepoScope(webID)} {
		_, err := h.cfg.Put(ctx, scope, config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAuto,
			Risk: config.RiskPolicy{LowBelow: 0.7, HighAbove: 0.95}}, "test", "")
		require.NoError(t, err)
	}
	lf.f.SetProtection(lf.api, "main", forge.Protection{Protected: true, RequiredChecks: []string{"ci"}})
	ses := lf.mention(t, h, "ana", true, nil)
	h.drain()

	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Equal(t, "pr_opened", got.Result.Outcome)
	require.Len(t, got.Result.PullRequests, 2)
	for _, p := range got.Result.PullRequests {
		assert.False(t, p.Draft, p.Repo)
	}
	assert.Empty(t, calls2(lf.f, "MergePR"))
	decided := auditOf(t, h, ses.ID, "merge.decide")
	require.Len(t, decided, 1)
	assert.Contains(t, string(decided[0].Detail), "merges cannot be made atomic")
}

// A linked repository whose merge policy is more careful sets the policy of
// the whole change.
func TestTheStrictestPolicyOfTheRepositoriesApplies(t *testing.T) {
	lf := newLinkedFixture(t)
	h := lf.harness(t, spanRecordings, spanGoals, map[string]config.RepoEntry{
		apiID: {Enabled: true, Linked: []string{webID}}, webID: {Enabled: true}})
	ctx := context.Background()
	_, err := h.cfg.Put(ctx, store.ScopeOrg, config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeAsk}, "test", "")
	require.NoError(t, err)
	_, err = h.cfg.Put(ctx, store.RepoScope(webID), config.ObjMergePolicy, config.MergePolicy{Mode: config.MergeDraftOnly}, "test", "")
	require.NoError(t, err)
	ses := lf.mention(t, h, "ana", true, nil)
	h.drain()

	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Equal(t, "draft_pr_opened", got.Result.Outcome)
	decided := auditOf(t, h, ses.ID, "merge.decide")
	require.Len(t, decided, 1)
	assert.Contains(t, string(decided[0].Detail), "the policy of "+webID+", which the change spans, is draft_only")
}

func TestLinkedRepositoriesARequestMayNotHave(t *testing.T) {
	lf := newLinkedFixture(t)
	h := lf.harness(t, spanRecordings, spanGoals, nil)
	lf.f.AddRepo("other/web", "main", map[string]string{"x": "y"})
	lf.f.AddRepo("acme/off", "main", map[string]string{"x": "y"})
	putRepos(t, h, map[string]config.RepoEntry{apiID: {Enabled: true, Linked: []string{webID}}, webID: {Enabled: true},
		sdkID: {Enabled: true}, "forgejo/other/web": {Enabled: true}})
	submit := func(trusted bool, inputs map[string]string) error {
		_, err := h.engine.Submit(context.Background(), store.Request{Surface: "cli", Kind: store.KindManual, Repo: apiID, Skill: "change",
			Text: "x", Inputs: inputs, Actor: store.Actor{ID: "ana", Trusted: trusted}})
		return err
	}
	for name, c := range map[string]struct {
		trusted bool
		inputs  map[string]string
		want    string
	}{
		"an untrusted request":          {false, map[string]string{"linked.sdk": sdkID}, "not allowed to name a linked repository"},
		"a repository not enabled":      {true, map[string]string{"linked.off": "forgejo/acme/off"}, "it is not enabled"},
		"a forge not configured":        {true, map[string]string{"linked.sdk": "gitlab/acme/sdk"}, "its forge is not configured"},
		"the session's own":             {true, map[string]string{"linked.api": apiID}, "the session's own repository"},
		"a name that is not its dir":    {true, map[string]string{"linked.frontend": webID}, "write it as linked.web"},
		"not a repository":              {true, map[string]string{"linked.web": "web"}, "is not forge/owner/name"},
		"a path that climbs":            {true, map[string]string{"linked.web": "forgejo/acme/../web"}, "is not forge/owner/name"},
		"two in one directory":          {true, map[string]string{"linked.web": "forgejo/other/web"}, "would both be cloned at .kojo/linked/web"},
		"a fixture session":             {true, map[string]string{"linked.sdk": sdkID, "KOJO_FIXTURE": "x/y"}, "fixture session has no linked"},
		"one configured and named, too": {true, map[string]string{"linked.web": webID}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := submit(c.trusted, c.inputs)
			if c.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, core.ErrRejected)
			assert.Contains(t, err.Error(), c.want)
		})
	}
}

// A private linked repository is not read for a session that can publish to
// a public one, and a public one is not written to from a private session.
// Neither fails the session: the requester is told.
func TestLinkedRepositoryVisibility(t *testing.T) {
	t.Run("private for a public session", func(t *testing.T) {
		lf := newLinkedFixture(t)
		h := lf.harness(t, spanRecordings, spanGoals, map[string]config.RepoEntry{
			apiID: {Enabled: true, Linked: []string{webID, secretID}}, webID: {Enabled: true}, secretID: {Enabled: true}})
		ses := lf.mention(t, h, "ana", true, nil)
		h.drain()

		got := h.session(ses.ID)
		require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
		assert.NotContains(t, stepNames(h, ses.ID), "clone linked secret")
		skipped := auditOf(t, h, ses.ID, "linked.skip")
		require.Len(t, skipped, 1)
		assert.Equal(t, secretID, skipped[0].Target)
		_, err := h.engine.Credentials().Resolve(core.WithLinked(context.Background(), "secret"), ses.ID, sandbox.CredentialRef{Name: "forgejo"})
		require.Error(t, err, "and no credential for it")
		comments := forgeCalls(lf.f, "Comment", lf.api)
		require.NotEmpty(t, comments)
		assert.Contains(t, comments[len(comments)-1].Text, "Linked repositories this session did not read:\n- "+secretID+": it is private and "+apiID+" is not")
	})
	t.Run("public for a private session", func(t *testing.T) {
		lf := newLinkedFixture(t)
		lf.f.SetPrivate(lf.api, true)
		h := lf.harness(t, spanRecordings, spanGoals, map[string]config.RepoEntry{
			apiID: {Enabled: true, Linked: []string{webID}}, webID: {Enabled: true}})
		ses := lf.mention(t, h, "ana", true, nil)
		h.drain()

		got := h.session(ses.ID)
		require.NotNil(t, got.Result)
		edits := toolResults(h, ses.ID, "edit_file")
		require.Len(t, edits, 1)
		assert.Contains(t, edits[0], "read-only in this session: it is public and "+apiID+" is private")
		assert.False(t, got.Result.Passed, "the page could not be changed")
		assert.Empty(t, forgeCalls(lf.f, "CreateBranch", lf.web))
	})
}

// A repository whose own files sit where linked repositories go is refused.
func TestARepositoryThatOccupiesTheLinkedDirectoryIsRefused(t *testing.T) {
	lf := newLinkedFixture(t)
	h := lf.harness(t, spanRecordings, spanGoals, nil)
	dir := lf.f.clones["acme/api"]
	writeFiles(t, dir, map[string]string{".kojo/linked/web/page.sh": "ours\n"})
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "occupy .kojo/linked")
	ses := lf.mention(t, h, "ana", true, nil)
	h.drain()

	got := h.session(ses.ID)
	assert.Equal(t, store.SessionFailed, got.Status)
	assert.Contains(t, got.Error, "tracks files under .kojo/linked")
	assert.Empty(t, calls2(lf.f, "CreateBranch"))
}
