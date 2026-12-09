package dashboard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
	builtin "github.com/xavidop/kojo/skills"
)

// The lines the recorded proposals add to the built-in triage skill. The
// second is only answered when the prompt carries the reason the first was
// rejected for.
const (
	labelLine      = "Add one label to every issue you triage."
	whichLabelLine = "Add exactly one of the labels bug, feature or question to every issue you triage."
	rejectReason   = "Say which labels."
)

// improveRecordings are the mock answers of the proposing call for triage.
func improveRecordings(t *testing.T) string {
	t.Helper()
	triage, err := fs.ReadFile(builtin.FS, "triage/SKILL.md")
	require.NoError(t, err)
	answer := func(match, line string) string {
		b, err := json.Marshal(map[string]any{"propose": true, "summary": "Tell triage to label the issue.", "reason": "",
			"skill_md": strings.TrimRight(string(triage), "\n") + "\n\n" + line + "\n", "goals_yaml": "",
			"changes": []map[string]any{{"change": "Ask for a label.", "evidence": []string{"E1", "E2"}}}})
		require.NoError(t, err)
		rec := "- purpose: improve\n"
		if match != "" {
			rec += "  match: " + fmt.Sprintf("%q", match) + "\n"
		}
		return rec + "  turns:\n    - json: " + string(b) + "\n"
	}
	return answer("", labelLine) + answer(rejectReason, whichLabelLine)
}

// lessons records n lessons maintainers taught triage in reviews.
func (e *env) lessons(n int) {
	e.t.Helper()
	for i := 1; i <= n; i++ {
		require.NoError(e.t, e.store.AddMemory(context.Background(), &store.Memory{Kind: store.MemoryLesson, Skill: "triage", Topic: "labels",
			Source: store.ReviewSource(i, "ana"), URL: fmt.Sprintf("https://forgejo.test/acme/api/pulls/%d", i),
			Content: "The triage note should say which label the issue gets."}))
	}
}

// drain runs the queue until nothing is left.
func (e *env) drain() {
	e.t.Helper()
	for i := 0; i < 50; i++ {
		ran, err := e.engine.RunOne(context.Background())
		require.NoError(e.t, err)
		if !ran {
			return
		}
	}
	e.t.Fatal("the queue did not drain")
}

// send makes a request as a signed-in person: their cookie, the CSRF header
// and a JSON body.
func send(t *testing.T, c *http.Client, method, u string, body, out any) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, rd)
	require.NoError(t, err)
	req.Header.Set("X-Kojo-Csrf", "1")
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	if out != nil && resp.StatusCode < 300 {
		require.NoError(t, json.Unmarshal(raw, out), string(raw))
	}
	return resp.StatusCode, string(raw)
}

type proposalPage struct {
	Proposal store.Proposal    `json:"proposal"`
	Draft    *store.SkillDraft `json:"draft"`
	Active   struct {
		Layer string            `json:"layer"`
		Files map[string]string `json:"files"`
	} `json:"active"`
	Change      *core.SkillChange `json:"change"`
	Eval        *store.EvalRun    `json:"eval"`
	Baseline    *store.EvalRun    `json:"baseline"`
	HasFixtures bool              `json:"has_fixtures"`
}

// Who may start, read, reject and approve a proposal, and that only a
// person activates one: no API token, whatever its role, through the
// proposal or through its draft.
func TestProposalsAPIAndWhoMayApprove(t *testing.T) {
	idp := newIDP(t)
	e := newEnv(t, func(b *config.Boot) {
		b.Server.Auth.OIDC = &config.OIDC{Issuer: idp.srv.URL, ClientID: "kojo-client", Scopes: []string{"openid", "email"}}
		b.Server.Auth.Admins = []string{"ana@acme.test"}
		b.Server.Auth.SessionSecret = "a-session-secret-for-the-test"
	})
	ctx := context.Background()
	_, err := e.cfg.Put(ctx, store.ScopeOrg, config.ObjRBAC, config.RBAC{Users: map[string][]string{"ana@acme.test": {config.RoleAdmin},
		"bo@acme.test": {config.RoleOperator}, "cy@acme.test": {config.RoleOperator}, "vi@acme.test": {config.RoleViewer}}}, "test", "")
	require.NoError(t, err)
	api := e.srv.URL + "/api/v1"
	var errBody struct {
		Error string `json:"error"`
	}

	// Off by default, and only an admin turns it on.
	start := map[string]any{"skill": "triage"}
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/proposals", start, &errBody))
	assert.Contains(t, errBody.Error, "not turned on")
	on := map[string]any{"content": map[string]any{"enabled": true, "skills": []string{"triage"}}}
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "PUT", "/api/v1/config/object?object=settings/improvement", on, nil))
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", "/api/v1/config/object?object=settings/improvement", on, nil))

	// One lesson is not a pattern.
	e.lessons(1)
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/proposals", start, &errBody))
	assert.Contains(t, errBody.Error, "not enough evidence")
	e.lessons(2)

	// Viewers and skill editors cannot start one; an operator can, once.
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", "/api/v1/proposals", start, nil))
	assert.Equal(t, http.StatusForbidden, e.call(editorTok, "POST", "/api/v1/proposals", start, nil))
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/proposals", map[string]any{"skill": "triage", "scope": "nowhere"}, nil))
	var started struct {
		Proposal store.Proposal `json:"proposal"`
		Session  store.Session  `json:"session"`
	}
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/proposals", start, &started))
	assert.Equal(t, store.ProposalProposing, started.Proposal.Status)
	assert.Equal(t, "token:operator", started.Proposal.RequestedBy)
	assert.Equal(t, store.KindImprove, started.Session.Request.Kind)
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/proposals", start, &errBody))
	assert.Contains(t, errBody.Error, "already has an open proposal")
	e.drain()

	// The listing is light; the proposal's page has what a person decides on.
	var list struct {
		Proposals []store.Proposal `json:"proposals"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/proposals?open=true&skill=triage", nil, &list))
	require.Len(t, list.Proposals, 1)
	first := list.Proposals[0]
	require.Equal(t, store.ProposalReady, first.Status, first.Note)
	assert.Empty(t, first.Files, "the listing leaves the files out")
	var page proposalPage
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/proposals/"+first.ID, nil, &page))
	require.NotNil(t, page.Draft)
	assert.Equal(t, store.ProposalAuthor, page.Draft.Author)
	assert.Contains(t, page.Draft.Files["SKILL.md"], labelLine)
	assert.Equal(t, "builtin", page.Active.Layer)
	assert.NotContains(t, page.Active.Files["SKILL.md"], labelLine)
	require.NotNil(t, page.Change)
	assert.Empty(t, page.Change.Widens)
	assert.Empty(t, page.Change.Loosens)
	require.NotNil(t, page.Eval)
	require.NotNil(t, page.Baseline)
	assert.Equal(t, store.ProposalAuthor, page.Eval.Author)
	assert.Equal(t, core.BaselineAuthor, page.Baseline.Author)
	assert.Len(t, page.Proposal.Evidence, 3)
	assert.Equal(t, []string{"E1", "E2"}, page.Proposal.Rationale[0].Evidence)
	var drafts struct {
		Drafts []store.SkillDraft `json:"drafts"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/drafts", nil, &drafts))
	require.Len(t, drafts.Drafts, 1, "the proposal's draft is listed; the measured copy of the version in use is gone")
	assert.Equal(t, first.ID, drafts.Drafts[0].ProposalID)

	// A rejection, with its reason; it cannot be undone, and its draft is gone.
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", "/api/v1/proposals/"+first.ID+"/reject", map[string]any{"reason": "no"}, nil))
	assert.Equal(t, http.StatusBadRequest, e.call(editorTok, "DELETE", "/api/v1/drafts/"+first.DraftID, nil, &errBody))
	assert.Contains(t, errBody.Error, "reject the proposal instead")
	var rejected store.Proposal
	require.Equal(t, http.StatusOK, e.call(operatorTok, "POST", "/api/v1/proposals/"+first.ID+"/reject", map[string]any{"reason": rejectReason}, &rejected))
	assert.Equal(t, store.ProposalRejected, rejected.Status)
	assert.Equal(t, rejectReason, rejected.Reason)
	assert.Equal(t, "token:operator", rejected.DecidedBy)
	assert.Equal(t, http.StatusNotFound, e.call(viewerTok, "GET", "/api/v1/drafts/"+first.DraftID, nil, nil))
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/proposals/"+first.ID+"/reject", nil, nil))

	// The next proposal is told why, and proposes something else.
	require.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/proposals", start, &started))
	e.drain()
	page = proposalPage{}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/proposals/"+started.Proposal.ID, nil, &page))
	second := page.Proposal
	require.Equal(t, store.ProposalReady, second.Status, second.Note)
	assert.Contains(t, page.Draft.Files["SKILL.md"], whichLabelLine)

	// No token approves it, whatever its role: not through the proposal,
	// and not by activating its draft.
	for _, tok := range []string{operatorTok, adminTok} {
		require.Equal(t, http.StatusForbidden, e.call(tok, "POST", "/api/v1/proposals/"+second.ID+"/approve", nil, &errBody))
		assert.Contains(t, errBody.Error, "only a person signed in to the dashboard")
		require.Equal(t, http.StatusForbidden, e.call(tok, "POST", "/api/v1/drafts/"+second.DraftID+"/activate", nil, &errBody))
		assert.Contains(t, errBody.Error, "only a person signed in to the dashboard")
	}

	// Nor does a person without the role activation needs.
	vi, _ := idp.signIn(t, e, "vi@acme.test")
	code, _ := send(t, vi, "POST", api+"/proposals/"+second.ID+"/approve", nil, nil)
	assert.Equal(t, http.StatusForbidden, code)

	// A person may edit the proposal, within the limits of a proposal.
	bo, _ := idp.signIn(t, e, "bo@acme.test")
	files := page.Draft.Files
	wider := map[string]string{"SKILL.md": strings.Replace(files["SKILL.md"], "set_output]", "set_output, exec]", 1),
		"goals.yaml": files["goals.yaml"], "kit.yaml": files["kit.yaml"]}
	code, body := send(t, bo, "PUT", api+"/drafts/"+second.DraftID, map[string]any{"files": wider, "version": page.Draft.Version}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, body, "may not widen the skill")
	assert.Contains(t, body, "the tool exec is added")
	looser := map[string]string{"SKILL.md": files["SKILL.md"], "kit.yaml": files["kit.yaml"],
		"goals.yaml": strings.Replace(files["goals.yaml"], "    - The note does not promise a fix or a date.\n", "", 1)}
	require.NotEqual(t, files["goals.yaml"], looser["goals.yaml"])
	code, body = send(t, bo, "PUT", api+"/drafts/"+second.DraftID, map[string]any{"files": looser, "version": page.Draft.Version}, nil)
	require.Equal(t, http.StatusOK, code, body)
	page = proposalPage{}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/proposals/"+second.ID, nil, &page))
	assert.Equal(t, "bo@acme.test", page.Proposal.EditedBy)
	assert.Equal(t, []string{`the rubric item "the note does not promise a fix or a date." is dropped or reworded`}, page.Proposal.Loosens)
	assert.Equal(t, page.Proposal.Loosens, page.Change.Loosens)
	assert.Empty(t, page.Proposal.EvalRunID, "what was measured is not what is there now")
	assert.Nil(t, page.Eval)

	// Another person edits it after bo: both are its editors.
	ana, _ := idp.signIn(t, e, "ana@acme.test")
	looser["SKILL.md"] += "\n"
	code, body = send(t, ana, "PUT", api+"/drafts/"+second.DraftID, map[string]any{"files": looser, "version": page.Draft.Version}, nil)
	require.Equal(t, http.StatusOK, code, body)
	page = proposalPage{}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/proposals/"+second.ID, nil, &page))
	assert.Equal(t, "ana@acme.test", page.Proposal.EditedBy)
	assert.Equal(t, []string{"bo@acme.test", "ana@acme.test"}, page.Proposal.Editors)

	// With a second reviewer required, nobody who edited it can approve it,
	// the last editor or an earlier one; someone else can, once the edited
	// draft is measured.
	pol := map[string]any{"content": map[string]any{"require_eval": true, "min_eval_pass_rate": 0.7, "require_second_reviewer": true}}
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", "/api/v1/config/object?object=settings/activation", pol, nil))
	for _, editor := range []*http.Client{bo, ana} {
		code, body = send(t, editor, "POST", api+"/proposals/"+second.ID+"/approve", nil, nil)
		assert.Equal(t, http.StatusBadRequest, code)
		assert.Contains(t, body, "you edited this proposal")
	}
	cy, _ := idp.signIn(t, e, "cy@acme.test")
	code, body = send(t, cy, "POST", api+"/proposals/"+second.ID+"/approve", nil, nil)
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, body, "needs an eval of this draft")
	require.Equal(t, http.StatusAccepted, e.call(editorTok, "POST", "/api/v1/drafts/"+second.DraftID+"/eval", nil, nil))
	var act struct {
		Via      string         `json:"via"`
		Revision store.Revision `json:"revision"`
	}
	code, body = send(t, cy, "POST", api+"/proposals/"+second.ID+"/approve", map[string]any{"message": "labels"}, &act)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "dashboard", act.Via)

	// The org's triage is now the proposal, and the proposal says who
	// approved it.
	rev, ok := e.cfg.Active(store.ScopeOrg, config.ObjSkillPrefix+"triage")
	require.True(t, ok)
	assert.Equal(t, "cy@acme.test", rev.Author)
	assert.Contains(t, string(rev.Content), "Add exactly one of the labels")
	got, err := e.store.GetProposal(ctx, second.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ProposalApproved, got.Status)
	assert.Equal(t, "cy@acme.test", got.DecidedBy)
	assert.Empty(t, got.DraftID)
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/proposals/"+second.ID+"/reject", nil, nil), "it is decided")
	code, _ = send(t, cy, "POST", api+"/proposals/"+second.ID+"/approve", nil, nil)
	assert.Equal(t, http.StatusBadRequest, code, "and has no draft left to approve")

	audit, err := e.store.ListAudit(ctx, store.AuditFilter{Action: "skill."})
	require.NoError(t, err)
	actions := map[string]string{}
	var updaters []string
	for _, a := range audit {
		actions[a.Action] = a.Actor
		if a.Action == "skill.draft.update" {
			updaters = append(updaters, a.Actor)
		}
	}
	assert.Equal(t, "cy@acme.test", actions["skill.activate"])
	assert.Equal(t, "cy@acme.test", actions["skill.proposal.approve"])
	assert.Equal(t, "token:operator", actions["skill.proposal.reject"])
	assert.ElementsMatch(t, []string{"bo@acme.test", "ana@acme.test"}, updaters)
	assert.Contains(t, actions, "skill.proposal.validate")
}

// An MCP client starts, reads and rejects proposals with its token, and has
// no way to approve one.
func TestProposalsOverMCP(t *testing.T) {
	e := newEnv(t, nil)
	require.Equal(t, http.StatusOK, e.call(adminTok, "PUT", "/api/v1/config/object?object=settings/improvement",
		map[string]any{"content": map[string]any{"enabled": true}}, nil))
	e.lessons(3)
	cs := mcpSession(t, e, operatorTok)
	out, text, failed := tool(t, cs, "kojo_proposal_start", map[string]any{"skill": "triage"})
	require.False(t, failed, text)
	p, _ := out["proposal"].(map[string]any)
	id, _ := p["id"].(string)
	require.NotEmpty(t, id, text)
	e.drain()
	_, text, failed = tool(t, cs, "kojo_proposals", map[string]any{"open": true})
	require.False(t, failed, text)
	assert.Contains(t, text, id)
	_, text, failed = tool(t, cs, "kojo_proposal", map[string]any{"id": id})
	require.False(t, failed, text)
	assert.Contains(t, text, `"status":"ready"`)
	assert.Contains(t, text, labelLine)
	var draftID string
	got, err := e.store.GetProposal(context.Background(), id)
	require.NoError(t, err)
	draftID = got.DraftID
	_, text, failed = tool(t, cs, "kojo_draft_activate", map[string]any{"id": draftID})
	assert.True(t, failed, text)
	assert.Contains(t, text, "403")
	_, text, failed = tool(t, cs, "kojo_proposal_reject", map[string]any{"id": id, "reason": "not now"})
	require.False(t, failed, text)
	got, err = e.store.GetProposal(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, store.ProposalRejected, got.Status)
	assert.Equal(t, "mcp", sessionSurface(t, e, got.SessionID), "the work is attributed to the MCP surface")
}

func sessionSurface(t *testing.T, e *env, id string) string {
	t.Helper()
	ses, err := e.store.GetSession(context.Background(), id)
	require.NoError(t, err)
	return ses.Request.Surface
}
