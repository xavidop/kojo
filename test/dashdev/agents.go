package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/agents"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/store"
)

// seedAgents sets up two coding-agent CLIs in settings/agents, so the Run
// dialog's Engine select lists them next to "Default", and declares two MCP
// servers in settings/mcp.
func seedAgents(ctx context.Context, cfg *config.Manager) error {
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjAgents, config.AgentSettings{
		Skills: map[string]string{"fix-bug": "claude-code", "reproduce-bug": "claude-code", "build-feature": "codex"},
		Engines: map[string]config.EngineConfig{
			"claude-code": {Credential: "anthropic", Model: "claude-sonnet-5-5", Version: "2.1.40", Price: &config.EnginePrice{InputPerMTok: 2, OutputPerMTok: 10, CachedInputPerMTok: 0.10},
				Egress: []string{"registry.npmjs.org"}, Plugins: []config.AgentPlugin{{Name: "superpowers", Source: "github.com/obra/superpowers",
					Ref: "0123456789abcdef0123456789abcdef01234567"}}},
			// A cached rate of 0: doctor's warning shows on the Agents page.
			"codex": {Credential: "openai", Model: "gpt-6.2-sol", Price: &config.EnginePrice{InputPerMTok: 2, OutputPerMTok: 10, CachedInputPerMTok: 0}, Web: true},
		},
	}, "dev@localhost", "two coding-agent CLIs for the demo"); err != nil {
		return err
	}
	_, err := cfg.Put(ctx, store.ScopeOrg, config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"linear": {URL: "https://mcp.linear.app/mcp", Credential: "linear", Tools: []string{"get_issue", "list_issues"}, Skills: []string{"fix-bug", "triage"}},
		"docs": {Command: []string{"npx", "-y", "@acme/docs-mcp"}, Egress: []string{"docs.acme.test"},
			Env:   map[string]config.MCPEnv{"DOCS_TOKEN": {Credential: "docs", Hosts: []string{"docs.acme.test"}}, "DOCS_LANG": {Value: "en"}},
			Tools: []string{"*"}, Skills: []string{"*"}},
	}}, "dev@localhost", "two MCP servers for the demo")
	return err
}

// liveTools stands in for what each server lists when kōjō connects to it. A
// description is outside text: the second tool's holds markup, which the page
// must show as text.
var liveTools = map[string][]map[string]any{
	"linear": {
		{"name": "get_issue", "description": "Read one issue with its comments.", "read_only": true, "destructive": false},
		{"name": "list_issues", "description": "List issues of a team, newest first.", "read_only": true, "destructive": false},
		{"name": "save_issue", "description": "Create or update an issue. <img src=x onerror=alert(1)>", "read_only": false, "destructive": true},
		{"name": "delete_comment", "description": "Delete a comment for good.", "read_only": false, "destructive": true},
	},
}

// demoBoot holds the credentials the demo's engines name. The values are
// made up; the stand-in for the providers refuses the one that says so.
var demoBoot = func() *config.Boot {
	b := &config.Boot{Dev: true, Credentials: map[string]config.NamedCredential{
		"anthropic": {Value: "demo-accepted"}, "openai": {Value: "demo-refused"},
		"xai": {Value: "demo-accepted"}, "gemini": {Value: "demo-accepted"},
	}}
	// The stand-in for the providers listens on loopback, which dev mode
	// alone does not open: the proxy's private hosts do, for doctor as for
	// kojo-proxy.
	b.Sandbox.Proxy.PrivateHosts = []string{"127.0.0.1"}
	return b
}()

// modelLists stands in for the providers' model lists: it answers 401 to the
// key that says it is refused and 200 to any other, so the demo shows one
// engine ready and one refused. It returns the stand-in's address.
func modelLists() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"x-api-key", "Authorization", "x-goog-api-key"} {
			if strings.Contains(r.Header.Get(h), "refused") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	return "http://" + ln.Addr().String(), nil
}

// engineVerdict is doctor's own check of an engine (doctor.CheckEngine), so
// the demo's wording is the server's. Only the provider is a stand-in: the
// check is pointed at it, and its address in the answer is written back as
// the provider's.
func engineVerdict(ctx context.Context, standIn, name string, cfg config.EngineConfig) map[string]string {
	real := "https://unknown"
	if ad, ok := agents.Get(name); ok {
		real = "https://" + ad.Key(cfg.BaseURL).Host
	}
	if cfg.BaseURL != "" {
		if u, err := url.Parse(cfg.BaseURL); err == nil && u.Host != "" {
			real = u.Scheme + "://" + u.Host
		}
	}
	cfg.BaseURL = standIn
	status, detail := doctor.CheckEngine(ctx, demoBoot, name, cfg)
	return map[string]string{"status": status, "detail": strings.ReplaceAll(detail, standIn, real)}
}

// fakeAgentAPI answers GET /api/v1/agents and GET /api/v1/mcp/servers in
// the server's own shape (internal/dashboard/agents.go) from the demo's
// configuration. The server's routes would ask the real providers and MCP
// servers, which the demo has no keys for: here the providers are a
// stand-in and the live tools are made up, but for the servers at the
// demo's fake (demo, nil with -no-agents) whose issuer, if they name one,
// is on loopback too, which are dialled for real with their logins, as the
// server's route dials them. Each server's login is read from logins, as
// the server's route reads it. Every other request goes to next, Connect
// only past loginGuard.
func fakeAgentAPI(next http.Handler, cfg *config.Manager, boot *config.Boot, logins *mcplogin.Resolver, demo *loginDemo) (http.Handler, error) {
	standIn, err := modelLists()
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/agents", func(w http.ResponseWriter, r *http.Request) {
		a := cfg.Snapshot(r.URL.Query().Get("repo")).Agents
		def := a.EngineFor("")
		names := make([]string, 0, len(a.Engines))
		for n := range a.Engines {
			names = append(names, n)
		}
		sort.Strings(names)
		skillsOn := func(engine string) []string {
			out := []string{}
			for s, e := range a.Skills {
				if e == engine {
					out = append(out, s)
				}
			}
			sort.Strings(out)
			return out
		}
		out := []map[string]any{{"engine": config.EngineKojo, "model": "", "version": "", "skills": skillsOn(config.EngineKojo),
			"default": def == config.EngineKojo,
			"doctor":  map[string]string{"status": doctor.OK, "detail": "kōjō's own agent: no coding-agent CLI"}}}
		for _, n := range names {
			e := a.Engines[n]
			out = append(out, map[string]any{"engine": n, "model": e.Model, "version": e.Version, "skills": skillsOn(n),
				"default": def == n, "doctor": engineVerdict(r.Context(), standIn, n, e)})
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("GET /api/v1/mcp/servers", func(w http.ResponseWriter, r *http.Request) {
		scope := r.URL.Query().Get("scope")
		repo := ""
		if strings.HasPrefix(scope, "repo:") {
			repo = strings.TrimPrefix(scope, "repo:")
		}
		mcp := cfg.Snapshot(repo).MCP
		servers := mcp.Servers
		names := make([]string, 0, len(servers))
		for n := range servers {
			names = append(names, n)
		}
		sort.Strings(names)
		out := []map[string]any{}
		for _, n := range names {
			s := servers[n]
			login := map[string]string{"kind": s.LoginKind(), "status": ""}
			if k := login["kind"]; k == "oauth" || k == "client_credentials" {
				if st, err := logins.State(r.Context(), mcp.LoginScope(n, repo), n, s); err == nil {
					login["status"] = st.Status
				}
			}
			e := map[string]any{"name": n, "tools_allowed": orEmpty(s.Tools), "skills": orEmpty(s.Skills), "live": nil, "login": login}
			// Only a url server is dialled: a command server runs in a sandbox.
			if s.URL != "" {
				e["url"] = s.URL
				if demo.serves(s.URL) && !loopbackOnly(s) {
					// An oauth.issuer elsewhere: its login would be read there.
					e["error"] = demoOnly
				} else if demo.serves(s.URL) {
					p := doctor.MCPProbe{Boot: boot, Logins: logins, Scope: mcp.LoginScope(n, repo)}
					if tools, failed := doctor.ListMCPTools(r.Context(), p, n, s); failed != "" {
						e["error"] = failed
					} else {
						e["live"] = liveOf(tools)
					}
				} else if tools, ok := liveTools[n]; ok {
					e["live"] = tools
				} else {
					e["error"] = "cannot connect: the connection was refused or could not be made"
				}
			} else {
				e["command"] = s.Command
			}
			out = append(out, e)
		}
		writeJSON(w, out)
	})
	// Connect, and every route that can write, go through the guard
	// (guard.go): the demo signs in on loopback only.
	guard := &loginGuard{cfg: cfg}
	mux.Handle("POST /api/v1/mcp/logins/connect", guard.connect(next))
	mux.Handle("/", guard.writes(next))
	return mux, nil
}

func orEmpty(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// seedAgentRun adds a session whose fix-bug ran on Claude Code, with a call
// of the linear MCP server inside it, and whose reproduce-bug fell back to
// kōjō's own agent.
func seedAgentRun(ctx context.Context, st store.Store, repo string, revisions map[string]string) error {
	start := time.Now().Add(-2*time.Hour - 20*time.Minute)
	ses, err := st.Enqueue(ctx, store.Request{Surface: "github", Kind: store.KindMention, Repo: repo, Number: 438,
		Title: "Deleting a user leaves their API keys", Text: "@kojo fix this",
		Actor: store.Actor{ID: "ana", Trusted: true}})
	if err != nil {
		return err
	}
	ses.Status, ses.StartedAt, ses.EndedAt = store.SessionSucceeded, start, start.Add(14*time.Minute)
	ses.Revisions = revisions
	ses.CostUSD, ses.TokensIn, ses.TokensOut = 1.92, 331000, 18400
	ses.Result = &store.SessionResult{Outcome: "draft_pr_opened", Passed: true,
		Summary: "Deleting a user now revokes their API keys in the same transaction, and a test covers a user with two keys.",
		Report:  "✅ **reproduce-bug** — 1 attempt(s), 1 file(s) changed (+22 −0)\n✅ **fix-bug** — 1 attempt(s), 2 file(s) changed (+14 −1)",
		Risk:    &store.Risk{Score: 0.2, Level: "low", Reasons: []string{"37 changed lines"}},
		PRURL:   "https://github.com/acme/api/pull/440", PRNumber: 440, Branch: "kojo/delete-user-revokes-keys"}
	if err := st.UpdateSession(ctx, ses); err != nil {
		return err
	}
	step := func(parent string, kind store.StepKind, name string, in, out any, offset, took time.Duration, cost float64) string {
		s := &store.Step{SessionID: ses.ID, ParentID: parent, Kind: kind, Name: name, Status: "ok", Input: raw(in), Output: raw(out),
			StartedAt: start.Add(offset), EndedAt: start.Add(offset + took), CostUSD: cost}
		if cost > 0 {
			s.Model, s.TokensIn, s.TokensOut = "claude-sonnet-5-5", int64(cost*300000), int64(cost*60000)
		}
		_ = st.AppendStep(ctx, s)
		return s.ID
	}
	step("", store.StepOrchestrator, "orchestrator", map[string]any{"tier": "strong", "messages": 1},
		map[string]any{"text": "Reproduce it, then fix it.", "tool_calls": []map[string]any{{"name": "delegate", "input": map[string]string{"skill": "reproduce-bug", "task": "Reproduce issue #438"}}}}, 0, 20*time.Second, 0.07)
	rep := step("", store.StepSubagent, "reproduce-bug", map[string]any{"task": "Reproduce issue #438.", "layer": "builtin", "tier": "strong"},
		map[string]any{"skill": "reproduce-bug", "passed": true, "attempts": 1, "summary": "TestDeleteUserRevokesKeys fails: the keys stay valid.",
			"engine": "kojo", "fallback": "Claude Code refuses to run as root"},
		30*time.Second, 3*time.Minute, 0)
	step(rep, store.StepModel, "subagent:reproduce-bug", map[string]any{"tier": "strong", "messages": 1},
		map[string]any{"text": "", "tool_calls": []map[string]any{{"name": "write_file"}}}, 40*time.Second, 40*time.Second, 0.21)
	step(rep, store.StepExec, "exec", map[string]string{"command": "go test ./internal/users/ -run TestDeleteUserRevokesKeys"},
		map[string]any{"exit_code": 1, "stdout": "--- FAIL: TestDeleteUserRevokesKeys (0.00s)"}, 2*time.Minute, 20*time.Second, 0)
	fix := step("", store.StepSubagent, "fix-bug", map[string]any{"task": "Fix issue #438 so that TestDeleteUserRevokesKeys passes.", "layer": "builtin", "tier": "strong"},
		map[string]any{"skill": "fix-bug", "passed": true, "attempts": 1, "summary": "Delete revokes the user's keys in the same transaction.", "engine": "claude-code"},
		4*time.Minute, 8*time.Minute, 0)
	run := step(fix, store.StepAgent, "claude-code run", map[string]any{"engine": "claude-code", "version": "2.1.40", "model": "claude-sonnet-5-5"},
		map[string]any{"outcome": "ok", "turns": 6, "cost_usd": 1.44, "reported_cost_usd": 1.38, "tokens_in": 280000, "tokens_out": 16100, "tokens_cached": 1210000, "exit": 0,
			"result": "Revoked the keys inside DeleteUser's transaction and added a test for a user with two keys.",
			"notes":  []string{"the CLI asked for a tool that is not offered: WebSearch (refused)"}}, 4*time.Minute+10*time.Second, 7*time.Minute, 0)
	step(run, store.StepModel, "subagent:fix-bug", map[string]any{"engine": "claude-code", "turn": 1, "tokens_cached": 96000},
		map[string]any{"text": "I will read the issue first.", "tool_calls": []map[string]any{{"name": "linear__get_issue"}}}, 4*time.Minute+20*time.Second, 15*time.Second, 0.31)
	step(run, store.StepTool, "linear__get_issue", map[string]string{"id": "ENG-438"},
		map[string]any{"title": "Deleting a user leaves their API keys", "state": "In Progress"}, 4*time.Minute+40*time.Second, 2*time.Second, 0)
	step(run, store.StepTool, "mcp__docs-plugin__search", map[string]string{"query": "api key revocation"},
		map[string]any{"hits": 3}, 4*time.Minute+50*time.Second, time.Second, 0)
	// Claude Code's own tools, under the names and with the arguments its
	// stream gives them.
	step(run, store.StepTool, "Read", map[string]string{"file_path": "internal/users/delete.go"},
		"     1\tpackage users\n     2\t\n     3\t// DeleteUser removes a user and what belongs to them.", 5*time.Minute, time.Second, 0)
	step(run, store.StepTool, "Edit", map[string]string{"file_path": "internal/users/delete.go",
		"old_string": "\tif err := tx.DeleteUser(ctx, id); err != nil {", "new_string": "\tif err := tx.RevokeKeys(ctx, id); err != nil {\n\t\treturn err\n\t}\n\tif err := tx.DeleteUser(ctx, id); err != nil {"},
		"The file internal/users/delete.go has been updated.", 6*time.Minute, time.Second, 0)
	step(run, store.StepExec, "Bash", map[string]string{"command": "go test ./internal/users/", "description": "Run the users package's tests"},
		"ok  \texample.com/acme/api/internal/users\t0.412s", 9*time.Minute, 20*time.Second, 0)
	step("", store.StepMerge, "merge policy", map[string]any{"mode": "draft_only", "files": 3, "added": 36, "removed": 1},
		map[string]any{"decision": map[string]string{"action": "draft_pr", "reason": "draft pull requests only"}}, 13*time.Minute, time.Second, 0)
	_ = st.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "session.start", Target: repo, At: start})
	return nil
}
