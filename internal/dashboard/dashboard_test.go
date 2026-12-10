package dashboard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/dashboard"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
	builtin "github.com/xavidop/kojo/skills"
)

const (
	adminTok    = "admin-token-0123456789"
	operatorTok = "operator-token-0123456789"
	editorTok   = "editor-token-0123456789"
	viewerTok   = "viewer-token-0123456789"
)

type env struct {
	t      *testing.T
	srv    *httptest.Server
	dash   *dashboard.Server
	store  *memory.Store
	cfg    *config.Manager
	forge  *forgetest.Fake
	evals  *fakeEval
	engine *core.Engine
}

// fakeEval records a finished eval run with the pass rate it is told.
type fakeEval struct {
	st   store.Store
	rate float64
	// noFixtures names skills that have no eval fixtures.
	noFixtures map[string]bool
	// engines are the engines StartOn was asked for, in order.
	engines []string
}

// StartOn makes fakeEval a dashboard.EngineEvaluator.
func (f *fakeEval) StartOn(ctx context.Context, skill, draftID, author, engine string) (string, error) {
	f.engines = append(f.engines, engine)
	return f.Start(ctx, skill, draftID, author)
}

func (f *fakeEval) HasFixtures(skill string) bool { return !f.noFixtures[skill] }

func (f *fakeEval) Start(ctx context.Context, skill, draftID, author string) (string, error) {
	run := &store.EvalRun{Skill: skill, DraftID: draftID, Author: author, Status: "done", PassRate: f.rate,
		Cases: []store.EvalCase{{Name: "case", Passed: f.rate >= 0.5, Attempts: 1}}}
	if err := f.st.PutEvalRun(ctx, run); err != nil {
		return "", err
	}
	return run.ID, nil
}

func newEnv(t *testing.T, mutate func(*config.Boot)) *env {
	t.Helper()
	return newEnvWith(t, mutate, nil)
}

// newEnvWith is newEnv with deps changing the dashboard's Deps before it is
// built, when it is set.
func newEnvWith(t *testing.T, mutate func(*config.Boot), deps func(*dashboard.Deps)) *env {
	t.Helper()
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "r.yaml"), []byte("- purpose: orchestrator\n  turns:\n    - text: ok\n"+improveRecordings(t)), 0o644))
	tiers := map[string]config.Tier{"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"}}
	boot := &config.Boot{
		Server: config.Server{PublicURL: "https://kojo.test", Auth: config.Auth{Tokens: []config.APIToken{
			{Name: "admin", Token: adminTok, Role: config.RoleAdmin}, {Name: "operator", Token: operatorTok, Role: config.RoleOperator},
			{Name: "editor", Token: editorTok, Role: config.RoleSkillEdit}, {Name: "viewer", Token: viewerTok, Role: config.RoleViewer}}}},
		Models:  config.Models{Recordings: dir, Tiers: tiers, Budgets: config.Budgets{PerSessionUSD: 10, PerDayUSD: 200}},
		Sandbox: config.Sandbox{Driver: config.DriverFake},
		Seed:    config.Seed{Activation: config.Activation{RequireEval: true, MinEvalPassRate: 0.7}},
	}
	boot.ApplyDefaults()
	if mutate != nil {
		mutate(boot)
	}
	gw, err := models.New(ctx, models.Options{Config: boot.Models, Logger: log, Getenv: func(string) string { return "" }})
	require.NoError(t, err)
	st := memory.New()
	cfg := config.NewManager(st, log)
	require.NoError(t, cfg.Load(ctx))
	require.NoError(t, cfg.Seed(ctx, boot, []string{"forgejo.test"}))
	f := forgetest.New("forgejo")
	forges := map[string]forge.Forge{"forgejo": f}
	resolver, err := skills.NewResolver(builtin.FS, cfg, func(name string) (skills.RepoReader, bool) {
		fg, ok := forges[name]
		return fg, ok
	})
	require.NoError(t, err)
	engine := &core.Engine{Store: st, Config: cfg, Skills: resolver, Models: gw, Driver: fake.New(), Forges: forges, DefaultImage: "img", Log: log}
	ev := &fakeEval{st: st, rate: 1}
	engine.Evals = ev
	d := dashboard.Deps{Boot: boot, Store: st, Config: cfg, Skills: resolver, Engine: engine, Models: gw,
		Forges: forges, Eval: ev, History: ev, Log: log, Version: "test", Schemas: map[string]json.RawMessage{"kit": json.RawMessage(`{"type":"object"}`)},
		Doctor: func(context.Context, bool) any { return map[string]any{"ok": true} }}
	if deps != nil {
		deps(&d)
	}
	dash, err := dashboard.New(ctx, d)
	require.NoError(t, err)
	srv := httptest.NewServer(dash.Handler())
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, dash: dash, store: st, cfg: cfg, forge: f, evals: ev, engine: engine}
}

// call makes an API request and decodes the JSON answer into out.
func (e *env) call(token, method, path string, body, out any) int {
	e.t.Helper()
	var rd io.Reader
	if s, ok := body.(string); ok {
		rd = strings.NewReader(s)
	} else if body != nil {
		b, err := json.Marshal(body)
		require.NoError(e.t, err)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	require.NoError(e.t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.srv.Client().Do(req)
	require.NoError(e.t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(e.t, err)
	if out != nil && len(raw) > 0 {
		require.NoError(e.t, json.Unmarshal(raw, out), string(raw))
	}
	return resp.StatusCode
}

func TestAuthAndRoles(t *testing.T) {
	e := newEnv(t, nil)
	assert.Equal(t, http.StatusUnauthorized, e.call("", "GET", "/api/v1/sessions", nil, nil), "no token, no access")
	assert.Equal(t, http.StatusUnauthorized, e.call("wrong-token", "GET", "/api/v1/sessions", nil, nil))
	assert.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/sessions", nil, nil))

	var me struct {
		Identity struct {
			Subject string   `json:"subject"`
			Roles   []string `json:"roles"`
		} `json:"identity"`
	}
	require.Equal(t, http.StatusOK, e.call(operatorTok, "GET", "/api/v1/me", nil, &me))
	assert.Equal(t, "token:operator", me.Identity.Subject)

	// Each step up the roles opens more.
	run := map[string]any{"text": "do something"}
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", "/api/v1/sessions", run, nil))
	assert.Equal(t, http.StatusForbidden, e.call(editorTok, "POST", "/api/v1/sessions", run, nil))
	assert.Equal(t, http.StatusAccepted, e.call(operatorTok, "POST", "/api/v1/sessions", run, nil))
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", "/api/v1/drafts", map[string]any{"name": "triage"}, nil))
	assert.Equal(t, http.StatusCreated, e.call(editorTok, "POST", "/api/v1/drafts", map[string]any{"name": "triage"}, nil))
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "GET", "/api/v1/users", nil, nil))
	assert.Equal(t, http.StatusOK, e.call(adminTok, "GET", "/api/v1/users", nil, nil))
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "GET", "/api/v1/config/export", nil, nil))

	// Requests for a repository that is not enabled (dry runs included), or
	// with reserved inputs, are refused.
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/sessions", map[string]any{"text": "x", "repo": "forgejo/acme/api"}, nil))
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/sessions", map[string]any{"text": "x", "repo": "forgejo/acme/api", "dry_run": true}, nil))
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/sessions", map[string]any{"text": "x", "inputs": map[string]string{"KOJO_FIXTURE": "a/b"}}, nil))
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/sessions", map[string]any{"text": "x", "draft_id": "drf_1"}, nil),
		"a draft cannot run in a real session")
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/sessions", `{"text":"x","surprise":1}`, nil))
	assert.Equal(t, http.StatusNotFound, e.call(viewerTok, "GET", "/api/v1/sessions/ses_missing", nil, nil))
	assert.Equal(t, http.StatusNotFound, e.call(viewerTok, "GET", "/api/v1/nope", nil, nil))
}

func TestCookieSessionsNeedTheCSRFHeader(t *testing.T) {
	// Dev mode without OIDC signs everyone in as a local admin, through the
	// same path a cookie session takes: no token, so the CSRF header counts.
	e := newEnv(t, func(b *config.Boot) { b.Dev = true })
	assert.Equal(t, http.StatusOK, e.call("", "GET", "/api/v1/sessions", nil, nil))
	assert.Equal(t, http.StatusForbidden, e.call("", "POST", "/api/v1/sessions", map[string]any{"text": "x"}, nil),
		"a state-changing request without the header is refused")

	req, err := http.NewRequest("POST", e.srv.URL+"/api/v1/sessions", strings.NewReader(`{"text":"x"}`))
	require.NoError(t, err)
	req.Header.Set("X-Kojo-Csrf", "1")
	resp, err := e.srv.Client().Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
}

// TestDevModeAnswersLocalNamesOnly: dev mode without OIDC makes every
// request without a token a local admin. A web page whose name its owner
// points at 127.0.0.1 (DNS rebinding) reaches a developer's kōjō from their
// browser as same-origin, CSRF header and all; only the Host header tells it
// apart. So the local admin is given only to requests made to a loopback
// name or to the public URL's host. Tokens and cookies are not affected:
// such a page has neither.
func TestDevModeAnswersLocalNamesOnly(t *testing.T) {
	e := newEnv(t, func(b *config.Boot) { b.Dev = true }) // public_url https://kojo.test
	do := func(method, path, host, token string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"text":"x"}`))
		r.Host = host
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Kojo-Csrf", "1")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		e.dash.Handler().ServeHTTP(rec, r)
		return rec.Code, rec.Body.String()
	}
	for _, host := range []string{"localhost", "localhost:8080", "LocalHost:8080", "127.0.0.1:9", "127.1.2.3", "[::1]:8080", "::1", "kojo.test", "KOJO.test:443"} {
		code, body := do("GET", "/api/v1/me", host, "")
		assert.Equal(t, http.StatusOK, code, "%s: %s", host, body)
	}
	// A name is compared by its ASCII letters' case only: strings.EqualFold
	// takes the long s (U+017F) for s and the Kelvin sign for k.
	for _, host := range []string{"evil.example", "evil.example:8080", "localhost.evil.example", "127.0.0.1.nip.io:8080", "kojo.test.evil.example", "10.0.0.5:8080", "",
		"localhoſt:8080", "Kojo.test"} {
		code, body := do("GET", "/api/v1/me", host, "")
		assert.Equal(t, http.StatusMisdirectedRequest, code, host)
		assert.Contains(t, body, "public_url", host)
		code, _ = do("POST", "/api/v1/sessions", host, "")
		assert.Equal(t, http.StatusMisdirectedRequest, code, "%s: no session is started", host)
		code, body = do("GET", "/api/v1/auth", host, "")
		assert.Equal(t, http.StatusOK, code)
		assert.Contains(t, body, `"signed_in":false`, host)
	}
	code, _ := do("GET", "/api/v1/me", "evil.example", adminTok)
	assert.Equal(t, http.StatusOK, code, "a token works whatever the name")
	list, err := e.store.ListSessions(context.Background(), store.SessionFilter{})
	require.NoError(t, err)
	assert.Empty(t, list)
}

func TestUIIsServedWithSecurityHeaders(t *testing.T) {
	e := newEnv(t, nil)
	for _, path := range []string{"/", "/sessions/ses_123", "/settings/models"} {
		resp, err := e.srv.Client().Get(e.srv.URL + path)
		require.NoError(t, err)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode, path)
		assert.Contains(t, resp.Header.Get("Content-Type"), "text/html", "client-side routes get the app: %s", path)
		assert.Contains(t, resp.Header.Get("Content-Security-Policy"), "default-src 'self'")
		assert.Equal(t, "DENY", resp.Header.Get("X-Frame-Options"))
		assert.NotEmpty(t, body)
	}
}

const draftSkill = `---
name: triage
description: Triage with our labels.
model_tier: fast
tools: [get_issue, comment]
---

Triage the issue and reply.
`

func TestSkillDraftTestEvalActivate(t *testing.T) {
	e := newEnv(t, nil)

	// Customise: a draft without files copies the built-in skill into the org scope.
	var d store.SkillDraft
	require.Equal(t, http.StatusCreated, e.call(editorTok, "POST", "/api/v1/drafts", map[string]any{"name": "triage"}, &d))
	assert.Equal(t, store.ScopeOrg, d.Scope)
	assert.Contains(t, d.Files["SKILL.md"], "name: triage")

	// Live validation: errors and limit errors come back separately.
	var val struct {
		Valid       bool     `json:"valid"`
		Errors      []string `json:"errors"`
		LimitErrors []string `json:"limit_errors"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "POST", "/api/v1/skills/validate", map[string]any{"files": map[string]string{"SKILL.md": "no front matter"}}, &val))
	assert.False(t, val.Valid)
	assert.NotEmpty(t, val.Errors)
	wide := map[string]string{"SKILL.md": draftSkill, "kit.yaml": "egress:\n  allow: [evil.example]\ncredentials:\n  - name: vault\n"}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "POST", "/api/v1/skills/validate", map[string]any{"scope": "org", "files": wide}, &val))
	assert.False(t, val.Valid)
	assert.Empty(t, val.Errors)
	assert.Len(t, val.LimitErrors, 2, "a draft cannot widen egress or add credentials beyond what an admin allowed")

	// Save with optimistic concurrency.
	files := map[string]string{"SKILL.md": draftSkill}
	require.Equal(t, http.StatusOK, e.call(editorTok, "PUT", "/api/v1/drafts/"+d.ID, map[string]any{"files": files, "version": d.Version}, &d))
	assert.Equal(t, 2, d.Version)
	assert.Equal(t, http.StatusConflict, e.call(editorTok, "PUT", "/api/v1/drafts/"+d.ID, map[string]any{"files": files, "version": 1}, nil))

	// Editors cannot activate; operators can, but the gate needs an eval first.
	assert.Equal(t, http.StatusForbidden, e.call(editorTok, "POST", "/api/v1/drafts/"+d.ID+"/activate", nil, nil))
	var errBody struct {
		Error string `json:"error"`
	}
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/drafts/"+d.ID+"/activate", nil, &errBody))
	assert.Contains(t, errBody.Error, "needs an eval")

	// A test run of a draft is a dry-run session that names the draft.
	var tested struct {
		Session store.Session `json:"session"`
	}
	require.Equal(t, http.StatusAccepted, e.call(editorTok, "POST", "/api/v1/drafts/"+d.ID+"/test", map[string]any{"text": "try it"}, &tested))
	assert.True(t, tested.Session.Request.DryRun)
	assert.Equal(t, d.ID, tested.Session.Request.DraftID)

	// An eval below the required pass rate does not open the gate.
	e.evals.rate = 0.5
	require.Equal(t, http.StatusAccepted, e.call(editorTok, "POST", "/api/v1/drafts/"+d.ID+"/eval", nil, nil))
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/drafts/"+d.ID+"/activate", nil, &errBody))
	assert.Contains(t, errBody.Error, "below the required 70%")
	e.evals.rate = 0.9
	require.Equal(t, http.StatusAccepted, e.call(editorTok, "POST", "/api/v1/drafts/"+d.ID+"/eval", nil, nil))

	// The draft's page carries its validation, the active version and the eval.
	var cur struct {
		Draft store.SkillDraft `json:"draft"`
		Valid bool             `json:"valid"`
		Eval  *store.EvalRun   `json:"eval"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/drafts/"+d.ID, nil, &cur))
	assert.True(t, cur.Valid)
	require.NotNil(t, cur.Eval)
	assert.InDelta(t, 0.9, cur.Eval.PassRate, 1e-9)

	var act struct {
		Via      string         `json:"via"`
		Revision store.Revision `json:"revision"`
	}
	require.Equal(t, http.StatusOK, e.call(operatorTok, "POST", "/api/v1/drafts/"+d.ID+"/activate", map[string]any{"message": "our labels"}, &act))
	assert.Equal(t, "dashboard", act.Via)
	assert.True(t, act.Revision.Active)
	assert.Equal(t, http.StatusNotFound, e.call(viewerTok, "GET", "/api/v1/drafts/"+d.ID, nil, nil), "an activated draft is gone")

	// The org's skill now overrides the built-in one.
	var list struct {
		Skills []struct {
			Name      string   `json:"name"`
			Layer     string   `json:"layer"`
			Overrides []string `json:"overrides"`
		} `json:"skills"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/skills", nil, &list))
	var found bool
	for _, s := range list.Skills {
		if s.Name == "triage" {
			found = true
			assert.Equal(t, "org", s.Layer)
			assert.Equal(t, []string{"builtin"}, s.Overrides)
		}
	}
	assert.True(t, found)
	assert.Len(t, list.Skills, 14)

	// Deleting it falls back to the built-in skill; every step was audited.
	require.Equal(t, http.StatusOK, e.call(operatorTok, "DELETE", "/api/v1/skills/triage", nil, nil))
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/skills", nil, &list))
	for _, s := range list.Skills {
		if s.Name == "triage" {
			assert.Equal(t, "builtin", s.Layer)
		}
	}
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "DELETE", "/api/v1/skills/fix-bug", nil, nil), "built-in skills cannot be deleted")
	audit, err := e.store.ListAudit(context.Background(), store.AuditFilter{Action: "skill."})
	require.NoError(t, err)
	actions := map[string]bool{}
	for _, a := range audit {
		actions[a.Action] = true
	}
	for _, want := range []string{"skill.draft.create", "skill.draft.update", "skill.draft.test", "skill.draft.eval", "skill.activate", "skill.delete"} {
		assert.True(t, actions[want], want)
	}
}

func TestSecondReviewerAndGitSourceOfTruth(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	repo := e.forge.AddRepo("acme/factory", "main", map[string]string{"README.md": "skills"})
	_, err := e.cfg.Put(ctx, store.ScopeOrg, config.ObjActivation, config.ActivationPolicy{RequireSecondReviewer: true}, "test", "")
	require.NoError(t, err)

	var d store.SkillDraft
	require.Equal(t, http.StatusCreated, e.call(operatorTok, "POST", "/api/v1/drafts", map[string]any{"name": "triage", "files": map[string]string{"SKILL.md": draftSkill}}, &d))
	var errBody struct {
		Error string `json:"error"`
	}
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/drafts/"+d.ID+"/activate", nil, &errBody))
	assert.Contains(t, errBody.Error, "second reviewer", "the author cannot activate their own draft")

	// With git as the org's source of truth, activating opens a pull request.
	_, err = e.cfg.Put(ctx, store.ScopeOrg, config.ObjSkillsSource, config.SkillsSourceSetting{Org: "git", Repo: "git", SkillsRepo: repo.String()}, "test", "")
	require.NoError(t, err)
	var act struct {
		Via         string            `json:"via"`
		PullRequest forge.PullRequest `json:"pull_request"`
	}
	require.Equal(t, http.StatusOK, e.call(adminTok, "POST", "/api/v1/drafts/"+d.ID+"/activate", map[string]any{"message": "labels"}, &act))
	assert.Equal(t, "git", act.Via)
	assert.NotZero(t, act.PullRequest.Number)
	var commit *forgetest.Call
	for _, c := range e.forge.Calls() {
		if c.Method == "CommitFiles" {
			commit = &c
		}
	}
	require.NotNil(t, commit)
	assert.True(t, strings.HasPrefix(commit.Branch, "kojo/skill-triage-"))
	assert.Equal(t, ".factory/skills/triage/SKILL.md", commit.Changes[0].Path)
	_, ok := e.cfg.Active(store.ScopeOrg, config.ObjSkillPrefix+"triage")
	assert.False(t, ok, "nothing changes in the dashboard: the skill goes live when the pull request lands")
}

// TestSecondReviewerIsNotAnEditor: with require_second_reviewer, whoever
// activates a draft must have written none of it. Checking the author alone
// let anyone who could edit a draft rewrite someone else's and activate the
// result on their own.
func TestSecondReviewerIsNotAnEditor(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	_, err := e.cfg.Put(ctx, store.ScopeOrg, config.ObjActivation, config.ActivationPolicy{RequireSecondReviewer: true}, "test", "")
	require.NoError(t, err)
	var errBody struct {
		Error string `json:"error"`
	}

	var d store.SkillDraft
	require.Equal(t, http.StatusCreated, e.call(editorTok, "POST", "/api/v1/drafts", map[string]any{"name": "triage", "files": map[string]string{"SKILL.md": draftSkill}}, &d))
	assert.Equal(t, []string{"token:editor"}, d.Editors)
	rewritten := strings.Replace(draftSkill, "Triage with our labels.", "Triage, rewritten by the operator.", 1)
	require.Equal(t, http.StatusOK, e.call(operatorTok, "PUT", "/api/v1/drafts/"+d.ID, map[string]any{"files": map[string]string{"SKILL.md": rewritten}, "version": d.Version}, &d))
	assert.Equal(t, []string{"token:editor", "token:operator"}, d.Editors, "everyone who wrote the draft is kept")

	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "POST", "/api/v1/drafts/"+d.ID+"/activate", nil, &errBody))
	assert.Contains(t, errBody.Error, "second reviewer", "who edited the draft cannot activate it")
	_, ok := e.cfg.Active(store.ScopeOrg, config.ObjSkillPrefix+"triage")
	assert.False(t, ok)

	// Someone who wrote none of it can.
	require.Equal(t, http.StatusOK, e.call(adminTok, "POST", "/api/v1/drafts/"+d.ID+"/activate", nil, nil))
	rev, ok := e.cfg.Active(store.ScopeOrg, config.ObjSkillPrefix+"triage")
	require.True(t, ok)
	assert.Equal(t, "token:admin", rev.Author)
	assert.Contains(t, string(rev.Content), "rewritten by the operator")
}

func TestConfigRevisionsAndRollback(t *testing.T) {
	e := newEnv(t, nil)
	path := "/api/v1/config/object?scope=org&object="

	var got struct {
		Revision store.Revision `json:"revision"`
		Role     string         `json:"role"`
		Changed  bool           `json:"changed"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", path+config.ObjModels, nil, &got))
	first := got.Revision.ID
	assert.Equal(t, config.RoleOperator, got.Role)
	var m config.ModelSettings
	require.NoError(t, json.Unmarshal(got.Revision.Content, &m))

	// Operators change budgets; viewers and editors do not.
	m.Budgets.PerDayUSD = 50
	body := map[string]any{"content": m, "message": "lower the cap"}
	assert.Equal(t, http.StatusForbidden, e.call(editorTok, "PUT", path+config.ObjModels, body, nil))
	require.Equal(t, http.StatusOK, e.call(operatorTok, "PUT", path+config.ObjModels, body, &got))
	assert.True(t, got.Changed)
	assert.Equal(t, first, got.Revision.ParentID)
	assert.InDelta(t, 50, e.cfg.Snapshot("").Models.Budgets.PerDayUSD, 1e-9, "live at once, no restart")
	require.Equal(t, http.StatusOK, e.call(operatorTok, "PUT", path+config.ObjModels, body, &got))
	assert.False(t, got.Changed, "the same content is not a new revision")

	// Invalid content is refused with the reason.
	var errBody struct {
		Error string `json:"error"`
	}
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "PUT", path+config.ObjModels, map[string]any{"content": map[string]any{"tiers": map[string]any{}}}, &errBody))
	assert.Contains(t, errBody.Error, "tier fast is required")

	// The merge policy, egress and access are the admin's.
	policy := map[string]any{"content": config.MergePolicy{Mode: config.MergeAsk}}
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "PUT", path+config.ObjMergePolicy, policy, nil))
	assert.Equal(t, http.StatusOK, e.call(adminTok, "PUT", path+config.ObjMergePolicy, policy, nil))
	assert.Equal(t, http.StatusBadRequest, e.call(adminTok, "PUT", path+"skill/triage", map[string]any{"content": map[string]any{"files": map[string]string{"SKILL.md": draftSkill}}}, nil),
		"skills only change through drafts")

	// A repository is only enabled once its default branch is protected.
	api := e.forge.AddRepo("acme/api", "main", map[string]string{"README.md": "api"})
	var refused struct {
		Error string `json:"error"`
	}
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "PUT", path+config.ObjRepos,
		map[string]any{"content": config.Repos{Repos: map[string]config.RepoEntry{api.String(): {Enabled: true}}}}, &refused))
	assert.Contains(t, refused.Error, "protect its default branch main first")
	assert.Equal(t, http.StatusBadRequest, e.call(operatorTok, "PUT", path+config.ObjRepos,
		map[string]any{"content": config.Repos{Repos: map[string]config.RepoEntry{api.String(): {Enabled: true, Auto: map[string]config.SkillList{"on_push": {"triage"}}}}}}, nil),
		"an unknown event is refused")
	e.forge.SetProtection(api, "main", forge.Protection{Protected: true, RequiredChecks: []string{"ci"}})

	// Operators enable repositories, but only an admin opts one into auto-merge.
	repos := func(auto bool) map[string]any {
		return map[string]any{"content": config.Repos{Repos: map[string]config.RepoEntry{"forgejo/acme/api": {Enabled: true, AllowAutoMerge: auto}}}}
	}
	assert.Equal(t, http.StatusOK, e.call(operatorTok, "PUT", path+config.ObjRepos, repos(false), nil))
	assert.Equal(t, http.StatusForbidden, e.call(operatorTok, "PUT", path+config.ObjRepos, repos(true), nil))
	assert.Equal(t, http.StatusOK, e.call(adminTok, "PUT", path+config.ObjRepos, repos(true), nil))

	// History, then rollback in one call.
	var hist struct {
		Revisions []store.Revision `json:"revisions"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/revisions?scope=org&object="+config.ObjModels, nil, &hist))
	require.Len(t, hist.Revisions, 2)
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "POST", "/api/v1/revisions/"+first+"/activate", nil, nil))
	require.Equal(t, http.StatusOK, e.call(operatorTok, "POST", "/api/v1/revisions/"+first+"/activate", nil, nil))
	assert.InDelta(t, 200, e.cfg.Snapshot("").Models.Budgets.PerDayUSD, 1e-9)

	// Export and apply.
	req, err := http.NewRequest("GET", e.srv.URL+"/api/v1/config/export", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := e.srv.Client().Do(req)
	require.NoError(t, err)
	doc, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(doc), "settings/merge_policy")
	edited := strings.Replace(string(doc), "mode: ask", "mode: draft_only", 1)
	var applied struct {
		DryRun  bool `json:"dry_run"`
		Results []struct {
			Object  string `json:"object"`
			Changed bool   `json:"changed"`
		} `json:"results"`
	}
	require.Equal(t, http.StatusOK, e.call(adminTok, "POST", "/api/v1/config/apply?dry_run=1", edited, &applied))
	changed := 0
	for _, r := range applied.Results {
		if r.Changed {
			changed++
			assert.Equal(t, config.ObjMergePolicy, r.Object)
		}
	}
	assert.Equal(t, 1, changed)
	assert.Equal(t, config.MergeAsk, e.cfg.Snapshot("").MergePolicy.Mode, "a dry run writes nothing")
	require.Equal(t, http.StatusOK, e.call(adminTok, "POST", "/api/v1/config/apply", edited, &applied))
	assert.Equal(t, config.MergeDraftOnly, e.cfg.Snapshot("").MergePolicy.Mode)

	// A skill in the document is checked like a draft before it goes live:
	// its files validate, it is the skill the object names, and its kit
	// stays inside the egress limits. One bad skill refuses the document.
	skillDoc := func(object, skillMD, kit string) string {
		doc := map[string]any{"version": 1, "objects": []any{map[string]any{"scope": "org", "object": object,
			"content": map[string]any{"files": map[string]string{"SKILL.md": skillMD, "kit.yaml": kit}}}}}
		b, err := json.Marshal(doc)
		require.NoError(t, err)
		return string(b)
	}
	const md = "---\nname: tidy\ndescription: Tidy the module files.\ntools: [read_file, exec]\n---\nRun go mod tidy.\n"
	require.Equal(t, http.StatusBadRequest, e.call(adminTok, "POST", "/api/v1/config/apply", skillDoc("skill/tidy", "no front matter", ""), &refused))
	assert.Contains(t, refused.Error, "skill/tidy")
	require.Equal(t, http.StatusBadRequest, e.call(adminTok, "POST", "/api/v1/config/apply", skillDoc("skill/other", md, ""), &refused))
	assert.Contains(t, refused.Error, "names the skill")
	require.Equal(t, http.StatusBadRequest, e.call(adminTok, "POST", "/api/v1/config/apply", skillDoc("skill/tidy", md, "egress:\n  allow: [evil.example.com]\n"), &refused))
	assert.Contains(t, refused.Error, "evil.example.com")
	_, has := e.cfg.Active(store.ScopeOrg, "skill/tidy")
	assert.False(t, has, "nothing was written")
	require.Equal(t, http.StatusOK, e.call(adminTok, "POST", "/api/v1/config/apply", skillDoc("skill/tidy", md, "egress:\n  allow: [proxy.golang.org]\n"), &applied))
	_, has = e.cfg.Active(store.ScopeOrg, "skill/tidy")
	assert.True(t, has)
}

// The session list leaves out each result's diff and where its lines came
// from; the session itself has them.
func TestSessionListLeavesDiffsOut(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	ses, err := e.store.Enqueue(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Repo: "forgejo/acme/api", Text: "fix it"})
	require.NoError(t, err)
	ses.Status = store.SessionSucceeded
	ses.Result = &store.SessionResult{Outcome: "draft_pr_opened", PRURL: "https://forge/pr/1", Diff: "+x\n",
		Provenance: &store.Provenance{Steps: map[string]store.ProvenanceStep{"stp_1": {Tool: "edit_file"}}}}
	require.NoError(t, e.store.UpdateSession(ctx, ses))

	var list struct {
		Sessions []struct {
			Result map[string]any `json:"result"`
		} `json:"sessions"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/sessions", nil, &list))
	require.Len(t, list.Sessions, 1)
	res := list.Sessions[0].Result
	assert.Equal(t, "draft_pr_opened", res["outcome"])
	assert.Equal(t, "https://forge/pr/1", res["pr_url"])
	assert.NotContains(t, res, "diff")
	assert.NotContains(t, res, "provenance")

	var one json.RawMessage
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/sessions/"+ses.ID, nil, &one))
	assert.Contains(t, string(one), `"diff":"+x\n"`, "the session has its diff")
	assert.Contains(t, string(one), `"provenance":`)
}

func TestAuditMemoryAndStats(t *testing.T) {
	e := newEnv(t, nil)
	var mem store.Memory
	require.Equal(t, http.StatusCreated, e.call(operatorTok, "POST", "/api/v1/memory", map[string]any{"topic": "testing", "content": "Run make test before pushing."}, &mem))
	var mems struct {
		Memories []store.Memory `json:"memories"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/memory?q=make+test", nil, &mems))
	require.Len(t, mems.Memories, 1)
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "DELETE", "/api/v1/memory/"+mem.ID, nil, nil))
	assert.Equal(t, http.StatusNoContent, e.call(operatorTok, "DELETE", "/api/v1/memory/"+mem.ID, nil, nil))

	var audit struct {
		Entries []store.AuditEntry `json:"entries"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/audit?action=memory.", nil, &audit))
	require.Len(t, audit.Entries, 2)
	assert.Equal(t, "token:operator", audit.Entries[0].Actor)

	var stats map[string]any
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/stats", nil, &stats))
	assert.Contains(t, stats, "by_status")
	var tools struct {
		Tools []skills.ToolInfo `json:"tools"`
		Tiers []string          `json:"tiers"`
	}
	require.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/tools", nil, &tools))
	assert.Len(t, tools.Tools, len(skills.Tools))
	assert.Equal(t, []string{"fast", "strong"}, tools.Tiers)
	assert.Equal(t, http.StatusOK, e.call(viewerTok, "GET", "/api/v1/schemas/kit", nil, nil))
	assert.Equal(t, http.StatusForbidden, e.call(viewerTok, "GET", "/api/v1/doctor", nil, nil))
	assert.Equal(t, http.StatusOK, e.call(operatorTok, "GET", "/api/v1/doctor", nil, nil))
}
