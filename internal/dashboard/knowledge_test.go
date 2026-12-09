package dashboard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/cli"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/dashboard"
	"github.com/xavidop/kojo/internal/store"
)

const (
	knowledgeRepo  = "forgejo/acme/api"
	knowledgeScope = "repo:" + knowledgeRepo
	// The words of a refused API token, for team memory and for skills.
	teamMemoryWords = "only a person signed in to the dashboard can approve or reject a change kōjō proposed to team memory; an API token cannot"
	skillWords      = "only a person signed in to the dashboard can approve a change kōjō proposed to its own skills; an API token cannot"
	// claimToken is the internal token of an approval's claim, which no
	// answer shows.
	claimToken = "claim-token-0f3a9c7e"
)

// knowledgeEnv is an env where people sign in (bo is an operator, vi a
// viewer, ana an admin) and the organization's curator is on.
func knowledgeEnv(t *testing.T) (*env, *idp) {
	t.Helper()
	p := newIDP(t)
	e := newEnv(t, func(b *config.Boot) {
		b.Server.Auth.OIDC = &config.OIDC{Issuer: p.srv.URL, ClientID: "kojo-client", Scopes: []string{"openid", "email"}}
		b.Server.Auth.Admins = []string{"ana@acme.test"}
		b.Server.Auth.SessionSecret = "a-session-secret-for-the-test"
	})
	put(t, e, store.ScopeOrg, config.ObjRBAC, config.RBAC{Users: map[string][]string{"ana@acme.test": {config.RoleAdmin},
		"bo@acme.test": {config.RoleOperator}, "vi@acme.test": {config.RoleViewer}}})
	e.curator(store.ScopeOrg, true)
	return e, p
}

// curator turns the curator of a scope on or off.
func (e *env) curator(scope string, on bool) {
	e.t.Helper()
	put(e.t, e, scope, config.ObjKnowledge, config.KnowledgeSettings{Curate: config.CurateSettings{Enabled: &on}})
}

// remember stores memories as they are given.
func (e *env) remember(ms ...*store.Memory) {
	e.t.Helper()
	for _, m := range ms {
		require.NoError(e.t, e.store.AddMemory(context.Background(), m))
	}
}

// memory reads one memory from the store.
func (e *env) memory(id string) *store.Memory {
	e.t.Helper()
	m, err := e.store.GetMemory(context.Background(), id)
	require.NoError(e.t, err)
	return m
}

// flag stores a flag of scope.
func (e *env) flag(f *store.Flag) *store.Flag {
	e.t.Helper()
	if f.Kind == "" {
		f.Kind = "wrong"
	}
	if f.About == "" {
		f.About = store.FlagAboutMemory
	}
	if f.What == "" {
		f.What = "What the flag " + f.ID + " says."
	}
	require.NoError(e.t, e.store.AddFlag(context.Background(), f))
	return f
}

// readyCuration stores a ready proposal of scope whose evidence names the
// memories (M1, M2, ...) and the flags (F1, F2, ...), as a curator's pass
// leaves one.
func (e *env) readyCuration(scope string, memories, flags []string, ops ...store.CurationOp) *store.Curation {
	e.t.Helper()
	var ev []store.Evidence
	for i, id := range flags {
		ev = append(ev, store.Evidence{Ref: "F" + string(rune('1'+i)), Kind: store.EvidenceFlag, FlagID: id})
	}
	for i, id := range memories {
		ev = append(ev, store.Evidence{Ref: "M" + string(rune('1'+i)), Kind: store.EvidenceMemory, MemoryID: id})
	}
	for i := range ops {
		ops[i].ID = "O" + string(rune('1'+i))
	}
	c := &store.Curation{Scope: scope, Status: store.CurationReady, Trigger: core.TriggerManual, Why: "manual",
		WorkingSet: memories, Flags: flags, Evidence: ev, Operations: ops, ReadyAt: time.Now().UTC()}
	require.NoError(e.t, e.store.PutCuration(context.Background(), c))
	return c
}

// raw makes an API request with a token and returns the status and the
// body as it came.
func (e *env) raw(token, method, path string, body any) (int, string) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(e.t, err)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	require.NoError(e.t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := e.srv.Client().Do(req)
	require.NoError(e.t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(e.t, err)
	return resp.StatusCode, string(b)
}

type flagList struct {
	Flags []store.Flag `json:"flags"`
}

type curationList struct {
	Proposals []store.Curation `json:"proposals"`
}

type curationPage struct {
	Proposal store.Curation          `json:"proposal"`
	Memories map[string]store.Memory `json:"memories"`
	Flags    map[string]store.Flag   `json:"flags"`
}

func ids[T any](list []T, id func(T) string) []string {
	out := []string{}
	for _, v := range list {
		out = append(out, id(v))
	}
	return out
}

func flagIDs(l flagList) []string { return ids(l.Flags, func(f store.Flag) string { return f.ID }) }

func memoryIDs(l memoryList) []string {
	return ids(l.Memories, func(m store.Memory) string { return m.ID })
}

// Who may read, dismiss, curate, restore, approve and reject: viewers read;
// operators change; only a person signed in decides a proposal, and the
// words a token gets say what is refused.
func TestKnowledgeAPIRoles(t *testing.T) {
	e, p := knowledgeEnv(t)
	e.remember(&store.Memory{ID: "mem_a", Kind: store.MemoryFact, Content: "Releases are cut by hand."},
		&store.Memory{ID: "mem_b", Kind: store.MemoryFact, Content: "Releases are on Tuesdays."})
	require.NoError(t, e.store.RetireMemory(context.Background(), "mem_b", ""))
	e.flag(&store.Flag{ID: "flag_1", Scope: store.ScopeOrg, Subject: "mem_a"})
	c := e.readyCuration(store.ScopeOrg, []string{"mem_a"}, []string{"flag_1"},
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_a"}, Reason: "Releases are automated now.", Evidence: []string{"M1", "F1"}})

	for _, path := range []string{"/api/v1/knowledge/flags", "/api/v1/knowledge/proposals", "/api/v1/knowledge/proposals/" + c.ID} {
		assert.Equal(t, http.StatusOK, e.call(viewerTok, "GET", path, nil, nil), path)
	}
	for path, body := range map[string]any{
		"/api/v1/knowledge/flags/flag_1/dismiss": map[string]any{"reason": "Not so."},
		"/api/v1/knowledge/curate":               map[string]any{"scope": "org"},
		"/api/v1/memory/mem_b/restore":           nil,
	} {
		var out apiError
		assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", path, body, &out), path)
		assert.Equal(t, "this needs the operator role", out.Error, path)
	}
	assert.Equal(t, store.FlagOpen, e.flagOf("flag_1").Status)
	assert.True(t, e.memory("mem_b").Retired())

	// No token decides a curator's proposal, whatever its role.
	for _, tok := range []string{operatorTok, adminTok} {
		for act, body := range map[string]any{"approve": map[string]any{"all": true}, "reject": map[string]any{"reason": "No."}} {
			var out apiError
			require.Equal(t, http.StatusForbidden, e.call(tok, "POST", "/api/v1/knowledge/proposals/"+c.ID+"/"+act, body, &out), act)
			assert.Equal(t, "forbidden: "+teamMemoryWords, out.Error, act)
		}
	}
	// A skill proposal keeps its own words, byte for byte.
	var out apiError
	require.Equal(t, http.StatusForbidden, e.call(operatorTok, "POST", "/api/v1/proposals/prp_none/approve", nil, &out))
	assert.Equal(t, "forbidden: "+skillWords, out.Error)
	assert.Equal(t, store.CurationReady, e.curationOf(c.ID).Status)

	// A person below the role is refused by it; a signed-in operator approves.
	api := e.srv.URL + "/api/v1"
	vi, _ := p.signIn(t, e, "vi@acme.test")
	code, body := send(t, vi, "POST", api+"/knowledge/proposals/"+c.ID+"/approve", map[string]any{"all": true}, nil)
	assert.Equal(t, http.StatusForbidden, code, body)
	bo, _ := p.signIn(t, e, "bo@acme.test")
	var approved store.Curation
	code, body = send(t, bo, "POST", api+"/knowledge/proposals/"+c.ID+"/approve", map[string]any{"all": true}, &approved)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, store.CurationApplied, approved.Status)
	assert.Equal(t, "bo@acme.test", approved.DecidedBy)
	assert.True(t, e.memory("mem_a").Retired())
	assert.Equal(t, store.FlagUsed, e.flagOf("flag_1").Status)

	// The operator restores the memory that was retired by hand.
	var restored store.Memory
	require.Equal(t, http.StatusOK, e.call(operatorTok, "POST", "/api/v1/memory/mem_b/restore", nil, &restored))
	assert.False(t, restored.Retired())
}

func (e *env) flagOf(id string) *store.Flag {
	e.t.Helper()
	f, err := e.store.GetFlag(context.Background(), id)
	require.NoError(e.t, err)
	return f
}

func (e *env) curationOf(id string) *store.Curation {
	e.t.Helper()
	c, err := e.store.GetCuration(context.Background(), id)
	require.NoError(e.t, err)
	return c
}

func TestKnowledgeFlagsFilters(t *testing.T) {
	e := newEnv(t, nil)
	e.flag(&store.Flag{ID: "flag_1", Scope: store.ScopeOrg, Skill: "fix-bug", About: store.FlagAboutMemory})
	e.flag(&store.Flag{ID: "flag_2", Scope: knowledgeScope, Repo: knowledgeRepo, Skill: "fix-bug", About: store.FlagAboutRepository})
	e.flag(&store.Flag{ID: "flag_3", Scope: knowledgeScope, Repo: knowledgeRepo, Skill: "triage", About: store.FlagAboutSource})
	e.flag(&store.Flag{ID: "flag_4", Scope: store.ScopeOrg, Repo: knowledgeRepo, About: store.FlagAboutSkill, Skill: "triage"})
	_, err := e.store.DecideFlags(context.Background(), []string{"flag_4"}, store.FlagDismissed, "ana@acme.test", "", "Not so.")
	require.NoError(t, err)

	list := func(query string) []string {
		t.Helper()
		var out flagList
		require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/knowledge/flags"+query, nil, &out), query)
		return flagIDs(out)
	}
	assert.Equal(t, []string{"flag_4", "flag_3", "flag_2", "flag_1"}, list(""), "newest first")
	assert.Equal(t, []string{"flag_4", "flag_1"}, list("?scope=org"))
	assert.Equal(t, []string{"flag_3", "flag_2"}, list("?scope="+knowledgeScope))
	assert.Equal(t, []string{"flag_4", "flag_3", "flag_2"}, list("?repo="+knowledgeRepo))
	assert.Equal(t, []string{"flag_2", "flag_1"}, list("?skill=fix-bug"))
	assert.Equal(t, []string{"flag_3", "flag_2", "flag_1"}, list("?status=open"))
	assert.Equal(t, []string{"flag_4"}, list("?status=dismissed"))
	assert.Equal(t, []string{"flag_3"}, list("?about=source"))
	assert.Equal(t, []string{"flag_2", "flag_1"}, list("?before=flag_3"))
	assert.Equal(t, []string{"flag_4", "flag_3"}, list("?limit=2"))
	assert.Equal(t, []string{"flag_3"}, list("?scope="+knowledgeScope+"&skill=triage&status=open"))

	for _, query := range []string{"?status=closed", "?about=people", "?scope=team"} {
		var out apiError
		assert.Equal(t, http.StatusBadRequest, e.call(viewerTok, "GET", "/api/v1/knowledge/flags"+query, nil, &out), query)
		assert.NotEmpty(t, out.Error, query)
	}
}

func TestDismissAFlag(t *testing.T) {
	e := newEnv(t, nil)
	e.flag(&store.Flag{ID: "flag_1", Scope: store.ScopeOrg})
	path := "/api/v1/knowledge/flags/flag_1/dismiss"

	var out apiError
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", path, nil, &out))
	assert.Contains(t, out.Error, "a dismissal needs a reason")
	require.Equal(t, http.StatusNotFound, e.call(operatorTok, "POST", "/api/v1/knowledge/flags/flag_none/dismiss",
		map[string]any{"reason": "Covered by the README."}, nil))

	var f store.Flag
	require.Equal(t, http.StatusOK, e.call(operatorTok, "POST", path, map[string]any{"reason": "Covered by the README."}, &f))
	assert.Equal(t, store.FlagDismissed, f.Status)
	assert.Equal(t, "token:operator", f.DismissedBy)
	assert.Equal(t, "Covered by the README.", f.Reason)
	assert.Equal(t, store.FlagDismissed, e.flagOf("flag_1").Status)

	out = apiError{}
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", path, map[string]any{"reason": "Again."}, &out))
	assert.Contains(t, out.Error, "the flag is dismissed, not open")
	assert.Equal(t, "Covered by the README.", e.flagOf("flag_1").Reason, "a second dismissal changes nothing")
	require.Len(t, e.auditOf("knowledge.flag.dismiss"), 1)
}

// A proposal's page has every memory and flag its operations and evidence
// name, retired ones included, and never a personal memory, whoever asks.
func TestKnowledgeProposalView(t *testing.T) {
	e := newEnv(t, nil)
	e.remember(&store.Memory{ID: "mem_live", Kind: store.MemoryFact, Content: "Deploys are on Fridays."},
		&store.Memory{ID: "mem_gone", Kind: store.MemoryFact, Content: "Deploys need a ticket."},
		&store.Memory{ID: "mem_seen", Kind: store.MemoryFact, Content: "Deploys are announced in #ops."},
		&store.Memory{ID: "mem_mine", Person: "email:ana@acme.test", Content: "Ana deploys on Mondays."})
	require.NoError(t, e.store.RetireMemory(context.Background(), "mem_gone", "mem_live"))
	e.flag(&store.Flag{ID: "flag_ev", Scope: store.ScopeOrg})
	e.flag(&store.Flag{ID: "flag_op", Scope: store.ScopeOrg})
	c := e.readyCuration(store.ScopeOrg, []string{"mem_seen"}, []string{"flag_ev"},
		store.CurationOp{Op: store.OpMerge, IDs: []string{"mem_live", "mem_gone"}, Content: "Deploys are on Fridays, with a ticket.",
			Kind: store.MemoryFact, Evidence: []string{"M1"}},
		// An operation whose ID names a personal memory: the curator never
		// proposes one, so this one was forged into the store.
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_mine", "mem_missing"}, Reason: "Forged.", Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpDismiss, Flag: "flag_op", Reason: "Covered.", Evidence: []string{"F1"}})
	c.BaseFiles = map[string]string{"conventions.md": "Wrap errors with %w.\n"}
	c.Approving = &store.CurationClaim{By: "cy@acme.test", Token: claimToken, At: time.Now().UTC()}
	require.NoError(t, e.store.PutCuration(context.Background(), c))

	for _, tok := range []string{viewerTok, adminTok} {
		code, body := e.raw(tok, "GET", "/api/v1/knowledge/proposals/"+c.ID, nil)
		require.Equal(t, http.StatusOK, code, body)
		assert.NotContains(t, body, claimToken)
		assert.NotContains(t, body, `"token"`)
		assert.NotContains(t, body, "mem_mine\":", "a personal memory is never on the page")
		assert.NotContains(t, body, "Ana deploys on Mondays.")
		var page curationPage
		require.NoError(t, json.Unmarshal([]byte(body), &page))
		assert.ElementsMatch(t, []string{"mem_live", "mem_gone", "mem_seen"}, slicesKeys(page.Memories))
		gone := page.Memories["mem_gone"]
		assert.True(t, gone.Retired())
		assert.Equal(t, "mem_live", gone.SupersededBy)
		assert.ElementsMatch(t, []string{"flag_ev", "flag_op"}, slicesKeys(page.Flags))
		assert.Equal(t, c.BaseFiles, page.Proposal.BaseFiles, "the page keeps the files the proposal was written against")
		require.NotNil(t, page.Proposal.Approving)
		assert.Equal(t, "cy@acme.test", page.Proposal.Approving.By)
	}

	// The listing leaves the files and the token out.
	code, body := e.raw(viewerTok, "GET", "/api/v1/knowledge/proposals", nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.NotContains(t, body, claimToken)
	assert.NotContains(t, body, `"token"`)
	assert.NotContains(t, body, "base_files")
	var list curationList
	require.NoError(t, json.Unmarshal([]byte(body), &list))
	require.Len(t, list.Proposals, 1)
	assert.Equal(t, "cy@acme.test", list.Proposals[0].Approving.By)

	require.Equal(t, http.StatusNotFound, e.call(viewerTok, "GET", "/api/v1/knowledge/proposals/cur_none", nil, nil))
}

func slicesKeys[V any](m map[string]V) []string { return slices.Collect(maps.Keys(m)) }

func TestKnowledgeProposalsFilters(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	older := &store.Curation{Scope: store.ScopeOrg, Status: store.CurationRejected, Reason: "No."}
	require.NoError(t, e.store.PutCuration(ctx, older))
	open := e.readyCuration(knowledgeScope, nil, nil, store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Content: "x"})
	list := func(query string) []string {
		t.Helper()
		var out curationList
		require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/knowledge/proposals"+query, nil, &out), query)
		return ids(out.Proposals, func(c store.Curation) string { return c.ID })
	}
	assert.ElementsMatch(t, []string{older.ID, open.ID}, list(""))
	assert.Equal(t, []string{open.ID}, list("?open=true"))
	assert.Equal(t, []string{open.ID}, list("?scope="+knowledgeScope))
	assert.Equal(t, []string{older.ID}, list("?status=rejected"))
	assert.Len(t, list("?limit=1"), 1)
	for _, query := range []string{"?status=done", "?scope=team"} {
		assert.Equal(t, http.StatusBadRequest, e.call(viewerTok, "GET", "/api/v1/knowledge/proposals"+query, nil, nil), query)
	}
}

// A person approves some of the operations, one with their own words: the
// rest are declined, and the edit is recorded with their name.
func TestApproveSomeOperationsWithAnEdit(t *testing.T) {
	e, p := knowledgeEnv(t)
	e.remember(&store.Memory{ID: "mem_x", Kind: store.MemoryFact, Content: "Releases are cut by hand."})
	c := e.readyCuration(store.ScopeOrg, []string{"mem_x"}, nil,
		store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Topic: "releases", Content: "Releases are cut on Tuesdays.", Evidence: []string{"M1"}},
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_x"}, Reason: "Releases are automated now.", Evidence: []string{"M1"}})
	bo, _ := p.signIn(t, e, "bo@acme.test")
	api := e.srv.URL + "/api/v1"

	// all and operations are two ways to choose: a body with both is
	// refused, even when operations names nothing the proposal has.
	code, body := send(t, bo, "POST", api+"/knowledge/proposals/"+c.ID+"/approve",
		map[string]any{"all": true, "operations": []string{"O99"}}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, body, "all approves every operation, operations names some: give one or the other")
	assert.Equal(t, store.CurationReady, e.curationOf(c.ID).Status)

	// An edit of an operation the proposal does not have changes nothing.
	code, body = send(t, bo, "POST", api+"/knowledge/proposals/"+c.ID+"/approve",
		map[string]any{"operations": []string{"O1"}, "edits": map[string]any{"O9": map[string]any{"content": "x"}}}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, body, "the proposal has no operation O9")

	var out store.Curation
	code, body = send(t, bo, "POST", api+"/knowledge/proposals/"+c.ID+"/approve", map[string]any{
		"operations": []string{"O1"},
		"edits":      map[string]any{"O1": map[string]any{"content": "Releases are cut on Wednesdays."}},
	}, &out)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, store.CurationPartlyApplied, out.Status)
	assert.Equal(t, "bo@acme.test", out.DecidedBy)
	require.Len(t, out.Operations, 2)
	add, retire := out.Operations[0], out.Operations[1]
	assert.Equal(t, store.OpApplied, add.Decision)
	assert.Equal(t, "bo@acme.test", add.EditedBy)
	assert.Equal(t, "Releases are cut on Tuesdays.", add.Original)
	assert.Equal(t, "Releases are cut on Wednesdays.", add.Content)
	assert.Equal(t, "releases", add.Topic, "an edit without a topic keeps the curator's")
	assert.Empty(t, add.OriginalTopic)
	assert.Equal(t, store.OpDeclined, retire.Decision)
	require.Len(t, add.New, 1)
	written := e.memory(add.New[0])
	assert.Equal(t, "Releases are cut on Wednesdays.", written.Content)
	assert.False(t, e.memory("mem_x").Retired())

	// Decided: a second approval is refused with the engine's words.
	code, body = send(t, bo, "POST", api+"/knowledge/proposals/"+c.ID+"/approve", map[string]any{"all": true}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, body, "the proposal is partly applied, not ready")
}

// A proposal another approval holds is refused with that approval's words,
// whether a person approves or rejects it; no answer shows the claim's
// token.
func TestKnowledgeConflictsKeepTheEnginesWords(t *testing.T) {
	e, p := knowledgeEnv(t)
	e.remember(&store.Memory{ID: "mem_x", Kind: store.MemoryFact, Content: "Releases are cut by hand."})
	c := e.readyCuration(store.ScopeOrg, []string{"mem_x"}, nil,
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_x"}, Reason: "Releases are automated now.", Evidence: []string{"M1"}})
	c.Approving = &store.CurationClaim{By: "cy@acme.test", Token: claimToken, At: time.Now().UTC()}
	c.PullRequest = &store.CurationPR{Branch: "kojo/knowledge-" + c.ID, HeadSHA: "abc123"}
	require.NoError(t, e.store.PutCuration(context.Background(), c))
	bo, _ := p.signIn(t, e, "bo@acme.test")
	api := e.srv.URL + "/api/v1"

	for act, body := range map[string]any{"approve": map[string]any{"all": true}, "reject": map[string]any{"reason": "No."}} {
		code, text := send(t, bo, "POST", api+"/knowledge/proposals/"+c.ID+"/"+act, body, nil)
		require.Equal(t, http.StatusConflict, code, act)
		var out apiError
		require.NoError(t, json.Unmarshal([]byte(text), &out))
		assert.Equal(t, "store: conflict: cy@acme.test is approving this proposal: try again in a few minutes", out.Error, act)
		assert.NotContains(t, text, claimToken, act)
	}
	got := e.curationOf(c.ID)
	assert.Equal(t, store.CurationReady, got.Status)
	assert.False(t, e.memory("mem_x").Retired())

	for _, path := range []string{"/api/v1/knowledge/proposals", "/api/v1/knowledge/proposals/" + c.ID} {
		code, body := e.raw(viewerTok, "GET", path, nil)
		require.Equal(t, http.StatusOK, code, body)
		assert.NotContains(t, body, claimToken, path)
		assert.NotContains(t, body, `"token"`, path)
		assert.Contains(t, body, `"pull_request"`, path)
	}
}

// A claim is shown as an approval at work only while the engine counts it
// as holding the proposal. One that ran out (an approval that died) stops
// no decision, and showing it would hide Approve and Reject on the page
// until the proposal expired. The API, MCP and `kojo knowledge proposals
// <id>` read the same answer. The engine's bound is a few minutes after
// the claim's last write: a minute old holds, an hour old does not.
func TestOnlyALiveClaimIsShownAsApproving(t *testing.T) {
	e, p := knowledgeEnv(t)
	ctx := context.Background()
	e.remember(&store.Memory{ID: "mem_x", Kind: store.MemoryFact, Content: "Releases are cut by hand."})
	c := e.readyCuration(store.ScopeOrg, []string{"mem_x"}, nil,
		store.CurationOp{Op: store.OpRetire, IDs: []string{"mem_x"}, Reason: "Releases are automated now.", Evidence: []string{"M1"}})
	claimed := func(age time.Duration) {
		t.Helper()
		cur := e.curationOf(c.ID)
		cur.Approving = &store.CurationClaim{By: "cy@acme.test", Token: claimToken, At: time.Now().Add(-age).UTC()}
		require.NoError(t, e.store.PutCuration(ctx, cur))
	}
	// Who each reader says is approving, "" for nobody.
	shown := func() map[string]string {
		t.Helper()
		by := func(v any) string {
			a, _ := v.(map[string]any)
			s, _ := a["by"].(string)
			return s
		}
		out := map[string]string{}
		var page map[string]any
		require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/knowledge/proposals/"+c.ID, nil, &page))
		out["api"] = by(page["proposal"].(map[string]any)["approving"])
		var list map[string]any
		require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/knowledge/proposals", nil, &list))
		out["api list"] = by(list["proposals"].([]any)[0].(map[string]any)["approving"])
		viewer := mcpSession(t, e, viewerTok)
		got, text, failed := tool(t, viewer, "kojo_knowledge_proposal", map[string]any{"id": c.ID})
		require.False(t, failed, text)
		out["mcp"] = by(got["proposal"].(map[string]any)["approving"])
		listed, text, failed := tool(t, viewer, "kojo_knowledge_proposals", nil)
		require.False(t, failed, text)
		out["mcp list"] = by(listed["proposals"].([]any)[0].(map[string]any)["approving"])
		var o, eo bytes.Buffer
		require.Equal(t, cli.ExitOK, cli.Main([]string{"--server", e.srv.URL, "--token", viewerTok, "knowledge", "proposals", c.ID}, &o, &eo), eo.String())
		if strings.Contains(o.String(), "It is being approved by cy@acme.test") {
			out["cli"] = "cy@acme.test"
		} else {
			out["cli"] = ""
		}
		return out
	}
	everywhere := func(who string) map[string]string {
		return map[string]string{"api": who, "api list": who, "mcp": who, "mcp list": who, "cli": who}
	}
	bo, _ := p.signIn(t, e, "bo@acme.test")
	approve := func(out any) (int, string) {
		return send(t, bo, "POST", e.srv.URL+"/api/v1/knowledge/proposals/"+c.ID+"/approve", map[string]any{"all": true}, out)
	}

	// A minute old, the claim holds: it is shown, and an approval is
	// refused in its words.
	claimed(time.Minute)
	assert.Equal(t, everywhere("cy@acme.test"), shown())
	code, body := approve(nil)
	require.Equal(t, http.StatusConflict, code, body)
	assert.Contains(t, body, "cy@acme.test is approving this proposal")

	// An hour old, it ran out: nobody is shown approving, and the proposal
	// is approved through the API.
	claimed(time.Hour)
	assert.Equal(t, everywhere(""), shown())
	var approved store.Curation
	code, body = approve(&approved)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, store.CurationApplied, approved.Status)
	assert.Equal(t, "bo@acme.test", approved.DecidedBy)
	assert.True(t, e.memory("mem_x").Retired())
}

// In git mode, an approval with a file opens a pull request: 202, the
// proposal approved, nothing applied yet.
func TestApproveAKnowledgeFileOpensAPullRequest(t *testing.T) {
	e, p := knowledgeEnv(t)
	ctx := context.Background()
	repo := e.forge.AddRepo("acme/api", "", map[string]string{"README.md": "api", ".factory/memory/conventions.md": "Wrap errors with %w.\n"})
	put(t, e, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{knowledgeRepo: {Enabled: true}}})
	put(t, e, knowledgeScope, config.ObjKnowledge, config.KnowledgeSettings{Git: config.KnowledgeGitPR})
	e.remember(&store.Memory{ID: "mem_d", Repo: knowledgeRepo, Kind: store.MemoryFact, Content: "Deploys go through ops/deploy.sh."})
	layer, err := e.engine.Skills.ReadRepo(ctx, knowledgeRepo)
	require.NoError(t, err)
	c := e.readyCuration(knowledgeScope, []string{"mem_d"}, nil,
		store.CurationOp{Op: store.OpFile, Path: "deploy.md", Content: "Deploys go through ops/deploy.sh.\n", Evidence: []string{"M1"}})
	c.Git, c.BaseSHA, c.BaseFiles = true, layer.SHA, maps.Clone(layer.MemoryFiles)
	require.NoError(t, e.store.PutCuration(ctx, c))

	bo, _ := p.signIn(t, e, "bo@acme.test")
	code, body := send(t, bo, "POST", e.srv.URL+"/api/v1/knowledge/proposals/"+c.ID+"/approve", map[string]any{"all": true}, nil)
	require.Equal(t, http.StatusAccepted, code, body)
	assert.NotContains(t, body, `"token"`)
	var out store.Curation
	require.NoError(t, json.Unmarshal([]byte(body), &out))
	assert.Equal(t, store.CurationApproved, out.Status)
	require.NotNil(t, out.PullRequest)
	assert.Positive(t, out.PullRequest.Number)
	assert.Equal(t, store.OpApproved, out.Operations[0].Decision)
	files := e.forge.Files(repo, out.PullRequest.Branch)
	assert.Equal(t, "Deploys go through ops/deploy.sh.\n", files[".factory/memory/deploy.md"])

	// Approved, its pull request open: a rejection is refused with the
	// engine's words.
	code, body = send(t, bo, "POST", e.srv.URL+"/api/v1/knowledge/proposals/"+c.ID+"/reject", map[string]any{"reason": "No."}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, body, "close its pull request to reject it")
}

func TestCurateNow(t *testing.T) {
	e := newEnv(t, nil)
	var out apiError
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/knowledge/curate", nil, &out))
	assert.Contains(t, out.Error, "the curator is not turned on for org")

	e.curator(store.ScopeOrg, true)
	var started struct {
		Proposal store.Curation `json:"proposal"`
		Session  store.Session  `json:"session"`
	}
	code, body := e.raw(operatorTok, "POST", "/api/v1/knowledge/curate", map[string]any{"scope": "org"})
	require.Equal(t, http.StatusAccepted, code, body)
	assert.NotContains(t, body, `"token"`)
	require.NoError(t, json.Unmarshal([]byte(body), &started))
	assert.Equal(t, store.CurationProposing, started.Proposal.Status)
	assert.Equal(t, store.ScopeOrg, started.Proposal.Scope)
	assert.Equal(t, "token:operator", started.Proposal.RequestedBy)
	assert.Equal(t, store.KindCurate, started.Session.Request.Kind)
	assert.Equal(t, "cli", started.Session.Request.Surface)

	out = apiError{}
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/knowledge/curate", map[string]any{}, &out))
	assert.Contains(t, out.Error, "org already has an open proposal")
	out = apiError{}
	require.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/knowledge/curate", map[string]any{"scope": "team"}, &out))
	assert.Contains(t, out.Error, "scope must be org or repo:")
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/knowledge/curate", `{"scope":"org","extra":1}`, nil))
}

func TestMemoryKindsAndRetired(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	e.remember(&store.Memory{ID: "mem_1", Kind: store.MemoryFact, Content: "Tests run with make test."},
		&store.Memory{ID: "mem_2", Kind: store.MemoryLesson, Skill: "fix-bug", Source: "review:12:ana", Content: "Keep fixes small."},
		&store.Memory{ID: "mem_3", Kind: store.MemoryProcedure, Content: "Release: tag, then push."},
		&store.Memory{ID: "mem_4", Kind: store.MemorySource, Server: "linear", Content: "Project Adder, team ENG."},
		&store.Memory{ID: "mem_5", Kind: store.MemorySource, Server: "docs", Content: "The handbook lives here."},
		&store.Memory{ID: "mem_6", Kind: store.MemoryFact, Content: "Deploys are on Fridays."},
		// A note the live mem_4 replaced: it is stored retired, since the
		// scope cannot hold two live notes on linear.
		&store.Memory{ID: "mem_7", Kind: store.MemorySource, Server: "linear", Content: "Project Adder, team OPS.",
			RetiredAt: time.Now().UTC(), SupersededBy: "mem_4"},
		&store.Memory{ID: "mem_p", Person: "token:admin", Kind: store.MemoryFact, Content: "The admin's own."})
	require.NoError(t, e.store.RetireMemory(ctx, "mem_6", "mem_1"))
	require.NoError(t, e.store.RetireMemory(ctx, "mem_p", ""))

	list := func(query string) []string {
		t.Helper()
		return memoryIDs(e.memories(viewerTok, query))
	}
	assert.ElementsMatch(t, []string{"mem_1", "mem_2", "mem_3"}, list(""), "source notes and retired memories are listed only when asked for")
	assert.Equal(t, []string{"mem_2"}, list("?kind=lesson"))
	assert.ElementsMatch(t, []string{"mem_4", "mem_5"}, list("?kind=source"))
	assert.Equal(t, []string{"mem_4"}, list("?kind=source&server=linear"))
	assert.Equal(t, []string{"mem_4"}, list("?server=linear"), "server lists the notes on that server: kind source is implied")
	assert.Equal(t, []string{"mem_7"}, list("?server=linear&retired=true"))
	assert.Equal(t, []string{"mem_6"}, list("?retired=true"), "retired memories that are not notes, and nobody's personal one")
	assert.Equal(t, []string{"mem_7"}, list("?kind=source&retired=true"))
	assert.ElementsMatch(t, []string{"mem_1", "mem_2", "mem_3"}, list("?retired=false"))
	for _, query := range []string{"?kind=rumour", "?retired=yes", "?q=deploys&retired=true", "?q=adder&kind=source", "?q=adder&server=linear"} {
		var out apiError
		assert.Equal(t, http.StatusBadRequest, e.call(viewerTok, "GET", "/api/v1/memory"+query, nil, &out), query)
		assert.NotEmpty(t, out.Error, query)
	}
	for _, kind := range []string{"fact", "lesson"} {
		var refused apiError
		require.Equal(t, http.StatusBadRequest, e.call(viewerTok, "GET", "/api/v1/memory?server=linear&kind="+kind, nil, &refused), kind)
		assert.Equal(t, "server lists the notes on one MCP server, whose kind is source: leave kind out or set it to source", refused.Error)
	}

	// A restore brings a retired memory back, without what replaced it.
	var m store.Memory
	require.Equal(t, http.StatusOK, e.call(operatorTok, "POST", "/api/v1/memory/mem_6/restore", nil, &m))
	assert.False(t, m.Retired())
	assert.Empty(t, m.SupersededBy)
	assert.Contains(t, list(""), "mem_6")
	assert.Empty(t, list("?retired=true"))
	require.Len(t, e.auditOf("memory.restore"), 1)

	// A live memory is a conflict, as a restore that lost a race to
	// another one is.
	var out apiError
	require.Equal(t, http.StatusConflict, e.call(operatorTok, "POST", "/api/v1/memory/mem_6/restore", nil, &out))
	assert.Equal(t, "store: conflict: mem_6 is not retired", out.Error)
	require.Len(t, e.auditOf("memory.restore"), 1, "audited once")
	// A note whose server has a live note in the scope stays retired.
	out = apiError{}
	require.Equal(t, http.StatusConflict, e.call(operatorTok, "POST", "/api/v1/memory/mem_7/restore", nil, &out))
	assert.Contains(t, out.Error, "mem_7 is a note on linear, which has a live note in this scope")
	// Someone else's personal memory does not exist for an operator; its
	// owner and an admin are told only team memory is restored.
	assert.Equal(t, http.StatusNotFound, e.call(operatorTok, "POST", "/api/v1/memory/mem_p/restore", nil, nil))
	out = apiError{}
	require.Equal(t, http.StatusBadRequest, e.call(adminTok, "POST", "/api/v1/memory/mem_p/restore", nil, &out))
	assert.Contains(t, out.Error, "only team memory is retired and restored")
	assert.Equal(t, http.StatusNotFound, e.call(operatorTok, "POST", "/api/v1/memory/mem_none/restore", nil, nil))
}

func TestAddASourceNote(t *testing.T) {
	e := newEnv(t, nil)
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"linear": {URL: "https://mcp.linear.test/mcp", Tools: []string{"list_issues"}},
	}})
	note := func(content string) map[string]any {
		return map[string]any{"kind": "source", "server": "linear", "topic": "Linear", "content": content}
	}

	var first, second store.Memory
	require.Equal(t, http.StatusCreated, e.call(operatorTok, "POST", "/api/v1/memory", note("Issues are in project Adder."), &first))
	assert.Equal(t, store.MemorySource, first.Kind)
	assert.Equal(t, "linear", first.Server)
	require.Equal(t, http.StatusCreated, e.call(operatorTok, "POST", "/api/v1/memory", note("Issues are in project Adder, team ENG."), &second))
	live := e.memories(viewerTok, "?kind=source&server=linear").Memories
	require.Len(t, live, 1, "one live note per scope and server")
	assert.Equal(t, second.ID, live[0].ID)
	old := e.memory(first.ID)
	assert.True(t, old.Retired())
	assert.Equal(t, second.ID, old.SupersededBy)
	saves := e.auditOf("memory.save")
	require.Len(t, saves, 2)
	replaced := slices.ContainsFunc(saves, func(a store.AuditEntry) bool {
		return a.Target == second.ID && strings.Contains(string(a.Detail), `"replaces":"`+first.ID+`"`)
	})
	assert.True(t, replaced, "the second save names the note it replaced")

	for name, body := range map[string]map[string]any{
		"an unknown server":       {"kind": "source", "server": "jira", "content": "Tickets."},
		"no server":               {"kind": "source", "content": "Tickets."},
		"a lesson":                {"kind": "lesson", "content": "Keep fixes small."},
		"an unknown kind":         {"kind": "rumour", "content": "Maybe."},
		"a server on a fact":      {"kind": "fact", "server": "linear", "content": "Tickets."},
		"a personal note":         {"kind": "source", "server": "linear", "scope": "personal", "content": "Mine."},
		"a note over 2,000 bytes": {"kind": "source", "server": "linear", "content": strings.Repeat("x", 2001)},
	} {
		var out apiError
		assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/memory", body, &out), name)
		assert.NotEmpty(t, out.Error, name)
	}
	var fact store.Memory
	require.Equal(t, http.StatusCreated, e.call(operatorTok, "POST", "/api/v1/memory", map[string]any{"kind": "procedure", "content": "Release: tag, then push."}, &fact))
	assert.Equal(t, store.MemoryProcedure, fact.Kind)
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", "/api/v1/memory", note("A viewer's note."), nil))

	// A repository that keeps its knowledge in git, with a file for the
	// note: the file is the note, so a row is refused, naming the file.
	e.forge.AddRepo("acme/api", "", map[string]string{".factory/memory/sources/linear.md": "The file says: project Adder.\n"})
	repoNote := note("Issues are in project API.")
	repoNote["repo"] = knowledgeRepo
	put(t, e, knowledgeScope, config.ObjKnowledge, config.KnowledgeSettings{Git: config.KnowledgeGitPR})
	var out apiError
	require.Equal(t, http.StatusConflict, e.call(operatorTok, "POST", "/api/v1/memory", repoNote, &out))
	assert.Contains(t, out.Error, ".factory/memory/sources/linear.md")
	assert.Empty(t, e.memories(viewerTok, "?kind=source&repo="+knowledgeRepo).Memories)

	// With git off it is a row, whatever files the repository has.
	put(t, e, knowledgeScope, config.ObjKnowledge, config.KnowledgeSettings{Git: config.KnowledgeGitOff})
	var row store.Memory
	require.Equal(t, http.StatusCreated, e.call(operatorTok, "POST", "/api/v1/memory", repoNote, &row))
	assert.Equal(t, knowledgeRepo, row.Repo)
	assert.Len(t, e.memories(viewerTok, "?kind=source&server=linear").Memories, 2, "the org's note and the repository's")
}

// failingNoteAdd fails every add of a source note, after before ran.
type failingNoteAdd struct {
	store.Store
	before func(context.Context)
}

func (s failingNoteAdd) AddMemory(ctx context.Context, m *store.Memory) error {
	if m.Kind != store.MemorySource {
		return s.Store.AddMemory(ctx, m)
	}
	if s.before != nil {
		s.before(ctx)
	}
	return errors.New("disk full")
}

// A note whose replacement is not saved is given back. When it changed in
// between (another restore made it live), the give-back is a conflict,
// which is an ordinary answer and not logged as an error.
func TestANoteWhoseReplacementFailsIsGivenBack(t *testing.T) {
	var logs bytes.Buffer
	var before func(context.Context)
	e := newEnvWith(t, nil, func(d *dashboard.Deps) {
		d.Store = failingNoteAdd{Store: d.Store, before: func(ctx context.Context) {
			if before != nil {
				before(ctx)
			}
		}}
		d.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"linear": {URL: "https://mcp.linear.test/mcp", Tools: []string{"list_issues"}},
	}})
	live := &store.Memory{ID: "mem_note", Kind: store.MemorySource, Server: "linear", Content: "Issues are in project Adder."}
	require.NoError(t, e.store.AddMemory(context.Background(), live))
	note := map[string]any{"kind": "source", "server": "linear", "content": "Issues are in project Adder, team ENG."}

	assert.Equal(t, http.StatusInternalServerError, e.call(operatorTok, "POST", "/api/v1/memory", note, nil))
	assert.False(t, e.memory(live.ID).Retired(), "the note is given back")

	before = func(ctx context.Context) {
		_, err := e.engine.RestoreMemory(ctx, live.ID, "ana@acme.test")
		require.NoError(t, err)
	}
	assert.Equal(t, http.StatusInternalServerError, e.call(operatorTok, "POST", "/api/v1/memory", note, nil))
	assert.False(t, e.memory(live.ID).Retired())
	assert.NotContains(t, logs.String(), "level=ERROR msg=\"give back")
}

// The notes of a repository that keeps its knowledge in git come with its
// note files, by server: a file is the note there, and the Memory page
// shows it in place of a row it cannot replace.
func TestARepositorysNotesComeWithItsNoteFiles(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddRepo("acme/api", "", map[string]string{
		".factory/memory/sources/linear.md": "Issues are in project Adder.\n",
		".factory/memory/testing.md":        "Run make test.\n",
	})
	type notes struct {
		Memories   []store.Memory             `json:"memories"`
		Files      map[string]core.SourceNote `json:"files"`
		FilesError string                     `json:"files_error"`
	}
	get := func(query string) notes {
		t.Helper()
		var out notes
		require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/memory"+query, nil, &out))
		return out
	}
	assert.Nil(t, get("?kind=source&repo="+knowledgeRepo).Files, "git is off: the files are not its knowledge")

	put(t, e, knowledgeScope, config.ObjKnowledge, config.KnowledgeSettings{Git: config.KnowledgeGitPR})
	want := map[string]core.SourceNote{"linear": {Path: ".factory/memory/sources/linear.md", Content: "Issues are in project Adder.\n"}}
	assert.Equal(t, want, get("?kind=source&repo="+knowledgeRepo).Files)
	assert.Equal(t, want, get("?server=linear&repo="+knowledgeRepo).Files, "server implies kind=source")
	assert.Nil(t, get("?kind=source").Files, "only a repository's notes come with its files")
	assert.Nil(t, get("?repo="+knowledgeRepo).Files, "only notes come with them")

	e.forge.SetError("GetRepo", errors.New("forge down"))
	got := get("?kind=source&repo=" + knowledgeRepo)
	assert.Nil(t, got.Files)
	assert.Equal(t, "the repository's .factory files could not be read on its forge", got.FilesError, "fixed words, not the forge's")
}

// Each knowledge tool calls its route, with the caller's role: a viewer
// reads and changes nothing; an operator dismisses, restores and curates.
func TestKnowledgeMCPTools(t *testing.T) {
	e := newEnv(t, nil)
	e.curator(store.ScopeOrg, true)
	put(t, e, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"linear": {URL: "https://mcp.linear.test/mcp", Tools: []string{"list_issues"}},
		"sentry": {URL: "https://mcp.sentry.test/mcp", Tools: []string{"get_issue"}},
	}})
	e.flag(&store.Flag{ID: "flag_1", Scope: store.ScopeOrg, Skill: "fix-bug"})
	e.flag(&store.Flag{ID: "flag_2", Scope: knowledgeScope, Repo: knowledgeRepo, Skill: "triage", About: store.FlagAboutSource})
	e.remember(&store.Memory{ID: "mem_old", Kind: store.MemoryFact, Content: "Deploys are on Fridays."})
	require.NoError(t, e.store.RetireMemory(context.Background(), "mem_old", ""))

	viewer := mcpSession(t, e, viewerTok)
	got, text, failed := tool(t, viewer, "kojo_knowledge_flags", map[string]any{"scope": knowledgeScope, "about": "source", "limit": 5})
	require.False(t, failed, text)
	flags, _ := got["flags"].([]any)
	require.Len(t, flags, 1, text)
	assert.Equal(t, "flag_2", flags[0].(map[string]any)["id"])
	_, text, failed = tool(t, viewer, "kojo_knowledge_proposals", map[string]any{"open": true})
	require.False(t, failed, text)
	for name, args := range map[string]map[string]any{
		"kojo_knowledge_curate":       {"scope": "org"},
		"kojo_knowledge_flag_dismiss": {"id": "flag_1", "reason": "Not so."},
		"kojo_memory_restore":         {"id": "mem_old"},
	} {
		_, text, failed := tool(t, viewer, name, args)
		assert.True(t, failed, "%s must be refused for a viewer: %s", name, text)
		assert.Contains(t, text, "403", name)
	}
	assert.Equal(t, store.FlagOpen, e.flagOf("flag_1").Status)
	assert.True(t, e.memory("mem_old").Retired())

	operator := mcpSession(t, e, operatorTok)
	// A dismissal's reason is required, and the tool's schema says so.
	tools, err := operator.ListTools(context.Background(), nil)
	require.NoError(t, err)
	var dismiss *sdk.Tool
	for _, tl := range tools.Tools {
		if tl.Name == "kojo_knowledge_flag_dismiss" {
			dismiss = tl
		}
	}
	require.NotNil(t, dismiss)
	schema, err := json.Marshal(dismiss.InputSchema)
	require.NoError(t, err)
	var shape struct {
		Required []string `json:"required"`
	}
	require.NoError(t, json.Unmarshal(schema, &shape))
	assert.ElementsMatch(t, []string{"id", "reason"}, shape.Required, "%s", schema)
	assert.Contains(t, dismiss.Description, "The reason is required")
	res, err := operator.CallTool(context.Background(), &sdk.CallToolParams{Name: "kojo_knowledge_flag_dismiss", Arguments: map[string]any{"id": "flag_1"}})
	assert.True(t, err != nil || res.IsError, "a dismissal without a reason is refused")
	assert.Equal(t, store.FlagOpen, e.flagOf("flag_1").Status)
	for _, empty := range []string{"", "   "} {
		_, text, failed := tool(t, operator, "kojo_knowledge_flag_dismiss", map[string]any{"id": "flag_1", "reason": empty})
		assert.True(t, failed, "an empty reason %q is refused: %s", empty, text)
		assert.Equal(t, store.FlagOpen, e.flagOf("flag_1").Status)
	}

	dismissed, text, failed := tool(t, operator, "kojo_knowledge_flag_dismiss", map[string]any{"id": "flag_1", "reason": "Covered by the README."})
	require.False(t, failed, text)
	assert.Equal(t, store.FlagDismissed, dismissed["status"])
	f := e.flagOf("flag_1")
	assert.Equal(t, store.FlagDismissed, f.Status)
	assert.Equal(t, "Covered by the README.", f.Reason)
	restored, text, failed := tool(t, operator, "kojo_memory_restore", map[string]any{"id": "mem_old"})
	require.False(t, failed, text)
	assert.Equal(t, "mem_old", restored["id"])
	assert.False(t, e.memory("mem_old").Retired())

	added, text, failed := tool(t, operator, "kojo_memory_add", map[string]any{"kind": "source", "server": "linear", "topic": "Linear", "content": "Project Adder."})
	require.False(t, failed, text)
	assert.Equal(t, "source", added["kind"])
	_, text, failed = tool(t, operator, "kojo_memory_add", map[string]any{"kind": "source", "server": "sentry", "topic": "Sentry", "content": "Project adder-errors."})
	require.False(t, failed, text)
	// The server filter reaches the store through the tool.
	listed, text, failed := tool(t, operator, "kojo_memory", map[string]any{"kind": "source", "server": "linear"})
	require.False(t, failed, text)
	assert.Contains(t, text, "Project Adder.")
	assert.NotContains(t, text, "adder-errors", "only linear's note")
	assert.Len(t, listed["memories"], 1)
	_, text, failed = tool(t, operator, "kojo_memory", map[string]any{"retired": true})
	require.False(t, failed, text)
	assert.NotContains(t, text, "mem_old", "restored")

	started, text, failed := tool(t, operator, "kojo_knowledge_curate", nil)
	require.False(t, failed, text)
	proposal, _ := started["proposal"].(map[string]any)
	require.NotNil(t, proposal, text)
	id, _ := proposal["id"].(string)
	require.NotEmpty(t, id, text)
	assert.Equal(t, "mcp", e.sessionOfCuration(id).Request.Surface)
	page, text, failed := tool(t, viewer, "kojo_knowledge_proposal", map[string]any{"id": id})
	require.False(t, failed, text)
	assert.Equal(t, id, page["proposal"].(map[string]any)["id"])
	open, text, failed := tool(t, viewer, "kojo_knowledge_proposals", map[string]any{"scope": "org", "status": "proposing", "limit": 5})
	require.False(t, failed, text)
	assert.Len(t, open["proposals"], 1, text)
}

// sessionOfCuration is the session that writes a proposal.
func (e *env) sessionOfCuration(id string) *store.Session {
	e.t.Helper()
	c := e.curationOf(id)
	s, err := e.store.GetSession(context.Background(), c.SessionID)
	require.NoError(e.t, err)
	return s
}

// The two MCP tools that read proposals show who is approving one, never
// the claim's token: they answer what the API answers.
func TestKnowledgeMCPReadsHideTheClaimToken(t *testing.T) {
	e := newEnv(t, nil)
	c := e.readyCuration(store.ScopeOrg, nil, nil, store.CurationOp{Op: store.OpAdd, Kind: store.MemoryFact, Content: "x"})
	c.Approving = &store.CurationClaim{By: "cy@acme.test", Token: claimToken, At: time.Now().UTC()}
	require.NoError(t, e.store.PutCuration(context.Background(), c))

	viewer := mcpSession(t, e, viewerTok)
	listed, text, failed := tool(t, viewer, "kojo_knowledge_proposals", nil)
	require.False(t, failed, text)
	assert.NotContains(t, text, claimToken)
	assert.NotContains(t, text, `"token"`)
	proposals, _ := listed["proposals"].([]any)
	require.Len(t, proposals, 1, text)
	assert.Equal(t, "cy@acme.test", proposals[0].(map[string]any)["approving"].(map[string]any)["by"])

	page, text, failed := tool(t, viewer, "kojo_knowledge_proposal", map[string]any{"id": c.ID})
	require.False(t, failed, text)
	assert.NotContains(t, text, claimToken)
	assert.NotContains(t, text, `"token"`)
	assert.Equal(t, "cy@acme.test", page["proposal"].(map[string]any)["approving"].(map[string]any)["by"])
}

// A list of flags or proposals holds at most 500, whatever limit asks for,
// and 100 when it asks for none.
func TestKnowledgeListsHoldAtMost500(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	for i := range 501 {
		e.flag(&store.Flag{ID: fmt.Sprintf("flag_%03d", i), Scope: store.ScopeOrg})
		require.NoError(t, e.store.PutCuration(ctx, &store.Curation{Scope: store.ScopeOrg, Status: store.CurationRejected, Reason: "No."}))
	}
	for _, query := range []string{"", "?limit=501", "?limit=1000"} {
		want := 500
		if query == "" {
			want = 100
		}
		var flags flagList
		require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/knowledge/flags"+query, nil, &flags), query)
		assert.Len(t, flags.Flags, want, query)
		var proposals curationList
		require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/knowledge/proposals"+query, nil, &proposals), query)
		assert.Len(t, proposals.Proposals, want, query)
	}
}
