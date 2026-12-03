package core_test

import (
	"context"
	"io/fs"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

const editSkill = `---
name: edit
description: Edit the notes.
model_tier: strong
tools: [read_file, write_file, edit_file, exec]
---

Edit what the task asks.
`

var notesFixture = fstest.MapFS{
	"notes.txt": {Data: []byte("one\ntwo\nthree\nfour\nfive\n")},
	"old.txt":   {Data: []byte("gone\nsoon\n")},
}

// Five steps change the workspace. The fourth overwrites a line the first
// wrote; a file is created and deleted again; an existing one is deleted.
const provenanceRecordings = `
- purpose: subagent:edit
  turns:
    - tool_calls:
        - { name: edit_file, input: { path: notes.txt, old_string: "two\nthree", new_string: "TWO\nTHREE", purpose: "shout two and three" } }
    - tool_calls:
        - { name: write_file, input: { path: scratch.txt, content: "temporary\n" } }
        - { name: read_file, input: { path: notes.txt } }
    - text: "Appending six, and the scratch file is no longer needed."
      tool_calls:
        - { name: exec, input: { command: "printf 'six\\n' >> notes.txt && rm scratch.txt" } }
    - tool_calls:
        - { name: edit_file, input: { path: notes.txt, old_string: "TWO", new_string: "deux" } }
    - tool_calls:
        - { name: exec, input: { command: "rm old.txt", purpose: "old.txt is unused" } }
    - text: "Done."
`

// stepIDs are the IDs of a session's steps named name, in order.
func stepIDs(h *harness, sessionID, name string) []string {
	var out []string
	for _, s := range h.steps(sessionID) {
		if s.Name == name && (s.Kind == store.StepTool || s.Kind == store.StepExec) {
			out = append(out, s.ID)
		}
	}
	return out
}

func fileOf(t *testing.T, rp store.RepoProvenance, path string) store.FileProvenance {
	t.Helper()
	for _, f := range rp.Files {
		if f.Path == path {
			return f
		}
	}
	t.Fatalf("no provenance for %s in %+v", path, rp.Files)
	return store.FileProvenance{}
}

func TestProvenanceNamesTheStepThatLastWroteEachLine(t *testing.T) {
	h := newHarness(t, provenanceRecordings, nil, nil)
	h.putSkill("edit", map[string]string{"SKILL.md": editSkill, "goals.yaml": "max_attempts: 1\n"})
	h.engine.Fixtures = func(string) (fs.FS, error) { return notesFixture, nil }
	h.engine.KeepSandboxes = true
	ctx := context.Background()
	ses, err := h.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindSkillTest, Skill: "edit", DryRun: true,
		Text: "edit the notes", Inputs: map[string]string{"KOJO_FIXTURE": "notes"}, Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	h.drain()

	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	require.NotNil(t, got.Result.Provenance)
	p := got.Result.Provenance
	require.Empty(t, p.Missing)
	require.Len(t, p.Repos, 1)
	rp := p.Repos[0]
	assert.Empty(t, rp.Dir, "the session's own repository")
	assert.Empty(t, rp.Missing)

	edits, execs := stepIDs(h, ses.ID, "edit_file"), stepIDs(h, ses.ID, "exec")
	require.Len(t, edits, 2)
	require.Len(t, execs, 2)
	shout, deux, appendSix, rmOld := edits[0], edits[1], execs[0], execs[1]

	// notes.txt ends as one, deux, THREE, four, five, six. "deux" is the
	// second edit's, which overwrote the first edit's TWO; THREE is still
	// the first edit's; six came from a command.
	notes := fileOf(t, rp, "notes.txt")
	assert.Equal(t, "M", notes.Status)
	assert.Equal(t, []store.LineBlock{{Start: 2, End: 2, Step: deux}, {Start: 3, End: 3, Step: shout}, {Start: 6, End: 6, Step: appendSix}}, notes.Added)
	// two and three were removed by the step whose snapshot first lacked
	// them: the first edit.
	assert.Equal(t, []store.LineBlock{{Start: 2, End: 3, Step: shout}}, notes.Removed)
	assert.Equal(t, deux, notes.Last)

	// A deleted file: every line was removed by the command that deleted it.
	old := fileOf(t, rp, "old.txt")
	assert.Equal(t, "D", old.Status)
	assert.Empty(t, old.Added)
	assert.Equal(t, []store.LineBlock{{Start: 1, End: 2, Step: rmOld}}, old.Removed)
	assert.Equal(t, rmOld, old.Last)

	// A file created and deleted again is not part of the change.
	assert.Len(t, rp.Files, 2)
	assert.NotContains(t, got.Result.Diff, "scratch.txt")

	// Each step is described: its number in the replay, its tool, its
	// skill and why, from the call's purpose, the model's text or the call.
	assert.Len(t, p.Steps, 4)
	assert.Equal(t, store.ProvenanceStep{Seq: seqOf(h, ses.ID, shout), Tool: "edit_file", Skill: "edit", Intent: "shout two and three"}, p.Steps[shout])
	assert.Equal(t, "Appending six, and the scratch file is no longer needed.", p.Steps[appendSix].Intent)
	assert.Equal(t, "exec", p.Steps[appendSix].Tool)
	assert.Equal(t, "edited notes.txt", p.Steps[deux].Intent)
	assert.Equal(t, "old.txt is unused", p.Steps[rmOld].Intent)

	// The snapshots are commits on a scratch ref: HEAD, the branches and
	// the index the core's diffs use did not move.
	require.Len(t, got.Sandboxes, 1)
	dir, err := h.driver.HostPath(got.Sandboxes[0], ".")
	require.NoError(t, err)
	base := git(t, dir, "rev-list", "--max-parents=0", "HEAD")
	assert.Equal(t, base, git(t, dir, "rev-parse", "HEAD"), "HEAD stays at the base commit")
	assert.Equal(t, "", git(t, dir, "branch", "--format=%(refname:short)", "--contains", "refs/kojo/provenance"), "no branch has the snapshots")
	subjects := git(t, dir, "log", "--format=%s", base+"..refs/kojo/provenance")
	assert.Equal(t, []string{"kojo-step " + rmOld, "kojo-step " + deux, "kojo-step " + appendSix, "kojo-step " + stepIDs(h, ses.ID, "write_file")[0],
		"kojo-step " + shout}, strings.Split(subjects, "\n"), "one commit per step that changed the tree, newest first; the read did not snapshot")
	assert.Contains(t, git(t, dir, "diff", "--cached", "--name-status", base), "notes.txt", "the core's own index is as its diffs left it")
}

func seqOf(h *harness, sessionID, stepID string) int {
	for _, s := range h.steps(sessionID) {
		if s.ID == stepID {
			return s.Seq
		}
	}
	return 0
}

// What changed before the subagent's first tool call (a kit's setup) is
// credited to no step.
func TestProvenanceDoesNotCreditSetupToATool(t *testing.T) {
	h := newHarness(t, `
- purpose: subagent:edit
  turns:
    - tool_calls:
        - { name: edit_file, input: { path: notes.txt, old_string: "five", new_string: "FIVE" } }
    - text: "Done."
`, nil, nil)
	h.putSkill("edit", map[string]string{"SKILL.md": editSkill, "goals.yaml": "max_attempts: 1\n",
		"kit.yaml": "setup:\n  - printf 'zero\\n' > setup.txt\n"})
	h.engine.Fixtures = func(string) (fs.FS, error) { return notesFixture, nil }
	ses, err := h.engine.Submit(context.Background(), store.Request{Surface: "cli", Kind: store.KindSkillTest, Skill: "edit", DryRun: true,
		Text: "edit the notes", Inputs: map[string]string{"KOJO_FIXTURE": "notes"}, Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	h.drain()

	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	rp := got.Result.Provenance.Repos[0]
	assert.Equal(t, []store.LineBlock{{Start: 1, End: 1}}, fileOf(t, rp, "setup.txt").Added, "the kit's setup is no tool call")
	edit := stepIDs(h, ses.ID, "edit_file")[0]
	assert.Equal(t, []store.LineBlock{{Start: 5, End: 5, Step: edit}}, fileOf(t, rp, "notes.txt").Added)
}

const linkedProvenanceRecordings = `
- purpose: subagent:change
  turns:
    - tool_calls:
        - { name: write_file, input: { path: api.sh, content: "route() { echo /items; }\nfresh() { echo /items/new; }\n", purpose: "a route for new items" } }
    - tool_calls:
        - { name: exec, input: { command: "printf 'more() { echo more; }\\n' >> .kojo/linked/web/page.sh", purpose: "a page for more" } }
    - tool_calls:
        - { name: edit_file, input: { path: .kojo/linked/web/page.sh, old_string: "echo items", new_string: "echo new items" } }
    - text: "Added the route and the page that lists it."
`

// Each linked repository has its own provenance, and each pull request
// says where its own lines came from.
func TestProvenanceOfLinkedRepositories(t *testing.T) {
	lf := newLinkedFixture(t)
	h := lf.harness(t, linkedProvenanceRecordings, "max_attempts: 1\n", nil)
	ses := lf.mention(t, h, "ana", true, nil)
	h.drain()

	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	p := got.Result.Provenance
	require.NotNil(t, p)
	require.Empty(t, p.Missing)
	require.Len(t, p.Repos, 2)
	api, web := p.Repos[0], p.Repos[1]
	assert.Equal(t, apiID, api.Repo)
	assert.Empty(t, api.Dir)
	assert.Equal(t, webID, web.Repo)
	assert.Equal(t, ".kojo/linked/web", web.Dir)

	write, exec, edit := stepIDs(h, ses.ID, "write_file")[0], stepIDs(h, ses.ID, "exec")[0], stepIDs(h, ses.ID, "edit_file")[0]
	assert.Equal(t, []store.LineBlock{{Start: 2, End: 2, Step: write}}, fileOf(t, api, "api.sh").Added)
	require.Len(t, api.Files, 1, "the linked repository is not part of the session's repository")
	page := fileOf(t, web, "page.sh")
	assert.Equal(t, []store.LineBlock{{Start: 1, End: 1, Step: edit}, {Start: 2, End: 2, Step: exec}}, page.Added)
	assert.Equal(t, []store.LineBlock{{Start: 1, End: 1, Step: edit}}, page.Removed)

	apiPR, webPR := forgeCalls(lf.f, "OpenPR", lf.api), forgeCalls(lf.f, "OpenPR", lf.web)
	require.Len(t, apiPR, 1)
	require.Len(t, webPR, 1)
	link := func(step string) string { return "https://kojo.test/sessions/" + ses.ID + "?step=" + step }
	apiBody, webBody := apiPR[0].PR.Body, webPR[0].PR.Body
	assert.Contains(t, apiBody, "## Where the changes came from")
	assert.Contains(t, apiBody, "- `api.sh`\n  - +2: [step "+strconv.Itoa(seqOf(h, ses.ID, write))+"]("+link(write)+") · write\\_file in change · a route for new items\n")
	assert.NotContains(t, apiBody, "page.sh")
	assert.Contains(t, webBody, "- `page.sh`\n  - +1, −1: [step "+strconv.Itoa(seqOf(h, ses.ID, edit))+"]("+link(edit)+") · edit\\_file in change · edited \\.kojo/linked/web/page\\.sh\n")
	assert.Contains(t, webBody, "  - +2: [step "+strconv.Itoa(seqOf(h, ses.ID, exec))+"]("+link(exec)+") · exec in change · a page for more\n")
	assert.NotContains(t, webBody, "api.sh")
	// The section is in the part of the description that is cut: before
	// the links between the pull requests and the footer.
	assert.Less(t, strings.Index(apiBody, "## Where the changes came from"), strings.Index(apiBody, "## Part of a change across 2 repositories"))
}

// A subagent that breaks the recording does not stop its session: the
// change is published, and the result and the description say that where
// it came from is missing.
func TestASessionWhoseProvenanceFailsStillPublishes(t *testing.T) {
	lf := newLinkedFixture(t)
	h := lf.harness(t, `
- purpose: subagent:change
  turns:
    - tool_calls:
        - { name: exec, input: { command: "rm -f .git/kojo-provenance-index && mkdir .git/kojo-provenance-index" } }
    - tool_calls:
        - { name: write_file, input: { path: api.sh, content: "route() { echo /items/new; }\n" } }
    - text: "Changed the route."
`, "max_attempts: 1\n", map[string]config.RepoEntry{apiID: {Enabled: true}})
	ses := lf.mention(t, h, "ana", true, nil)
	h.drain()

	got := h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Equal(t, "draft_pr_opened", got.Result.Outcome)
	require.NotNil(t, got.Result.Provenance)
	assert.Contains(t, got.Result.Provenance.Missing, "a snapshot of the session's repository failed: git add")
	assert.Empty(t, got.Result.Provenance.Repos)

	commits := forgeCalls(lf.f, "CommitFiles", lf.api)
	require.Len(t, commits, 1)
	require.Len(t, commits[0].Changes, 1)
	assert.Equal(t, "api.sh", commits[0].Changes[0].Path, "the change is published whole")
	prs := forgeCalls(lf.f, "OpenPR", lf.api)
	require.Len(t, prs, 1)
	assert.Contains(t, prs[0].PR.Body, "## Where the changes came from\n\nNot available for this change: a snapshot of the session")
	assert.Contains(t, prs[0].PR.Body, "Requested by ana", "the rest of the description is whole")
}
