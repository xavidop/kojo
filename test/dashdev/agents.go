package main

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
)

// seedAgents sets up two coding-agent CLIs in settings/agents, so the Run
// dialog's Engine select lists them next to "Default", and declares two MCP
// servers in settings/mcp.
func seedAgents(ctx context.Context, cfg *config.Manager) error {
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjAgents, config.AgentSettings{
		Skills: map[string]string{"fix-bug": "claude-code", "reproduce-bug": "claude-code", "build-feature": "codex"},
		Engines: map[string]config.EngineConfig{
			"claude-code": {Credential: "anthropic", Model: "claude-sonnet-5-5", Price: &config.Price{InputPerMTok: 3, OutputPerMTok: 15},
				Egress: []string{"registry.npmjs.org"}, Plugins: []config.AgentPlugin{{Name: "superpowers", Source: "github.com/obra/superpowers",
					Ref: "0123456789abcdef0123456789abcdef01234567"}}},
			"codex": {Credential: "openai", Model: "gpt-6.2-sol", Price: &config.Price{InputPerMTok: 5, OutputPerMTok: 25}, Web: true},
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
		{"name": "get_issue", "description": "Read one issue with its comments.", "read_only": true},
		{"name": "list_issues", "description": "List issues of a team, newest first.", "read_only": true},
		{"name": "save_issue", "description": "Create or update an issue. <img src=x onerror=alert(1)>", "destructive": true},
		{"name": "delete_comment", "description": "Delete a comment for good.", "destructive": true},
	},
}

// cliVersions are the versions the demo's CLIs report.
var cliVersions = map[string]string{"claude-code": "2.1.40", "codex": "0.58.0", "grok": "0.9.3", "agy": "1.4.2"}

// fakeAgentAPI answers the two endpoints the server side builds elsewhere
// (GET /api/v1/agents and GET /api/v1/mcp/servers) from the demo's
// configuration, with live tools made up.
func fakeAgentAPI(next http.Handler, cfg *config.Manager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/agents", func(w http.ResponseWriter, r *http.Request) {
		repo := r.URL.Query().Get("repo")
		a := cfg.Snapshot(repo).Agents
		names := []string{config.EngineKojo}
		for n := range a.Engines {
			names = append(names, n)
		}
		sort.Strings(names[1:])
		out := []map[string]any{}
		for _, n := range names {
			skills := []string{}
			for s, e := range a.Skills {
				if e == n {
					skills = append(skills, s)
				}
			}
			sort.Strings(skills)
			e := map[string]any{"engine": n, "skills": skills, "default": a.Default == n || (a.Default == "" && n == config.EngineKojo)}
			doctor := map[string]string{"status": "ok", "detail": "kōjō's own agent loop"}
			if n != config.EngineKojo {
				e["model"], e["version"] = a.Engines[n].Model, cliVersions[n]
				doctor = map[string]string{"status": "ok", "detail": "ready"}
				if n == "codex" {
					doctor = map[string]string{"status": "fail", "detail": "the key was refused (HTTP 401)"}
				}
			}
			e["doctor"] = doctor
			out = append(out, e)
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("GET /api/v1/mcp/servers", func(w http.ResponseWriter, r *http.Request) {
		scope := r.URL.Query().Get("scope")
		repo := ""
		if strings.HasPrefix(scope, "repo:") {
			repo = strings.TrimPrefix(scope, "repo:")
		}
		servers := cfg.Snapshot(repo).MCP.Servers
		names := make([]string, 0, len(servers))
		for n := range servers {
			names = append(names, n)
		}
		sort.Strings(names)
		out := []map[string]any{}
		for _, n := range names {
			s := servers[n]
			e := map[string]any{"name": n, "tools_allowed": s.Tools, "skills": s.Skills, "live": nil, "error": ""}
			if s.URL != "" {
				e["url"] = s.URL
			} else {
				e["command"] = s.Command
			}
			// Only a url server is dialled: a command server runs in a sandbox.
			if s.URL != "" {
				if tools, ok := liveTools[n]; ok {
					e["live"] = tools
				} else {
					e["error"] = "connection refused: nothing listens at the server's address"
				}
			}
			out = append(out, e)
		}
		writeJSON(w, out)
	})
	mux.Handle("/", next)
	return mux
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
		map[string]any{"outcome": "ok", "turns": 6, "cost_usd": 1.44, "reported_cost_usd": 1.38, "tokens_in": 280000, "tokens_out": 16100, "exit": 0,
			"result": "Revoked the keys inside DeleteUser's transaction and added a test for a user with two keys.",
			"notes":  []string{"the CLI asked for a tool that is not offered: WebSearch (refused)"}}, 4*time.Minute+10*time.Second, 7*time.Minute, 0)
	step(run, store.StepModel, "subagent:fix-bug", map[string]any{"engine": "claude-code", "turn": 1},
		map[string]any{"text": "I will read the issue first.", "tool_calls": []map[string]any{{"name": "linear__get_issue"}}}, 4*time.Minute+20*time.Second, 15*time.Second, 0.31)
	step(run, store.StepTool, "linear__get_issue", map[string]string{"id": "ENG-438"},
		map[string]any{"title": "Deleting a user leaves their API keys", "state": "In Progress"}, 4*time.Minute+40*time.Second, 2*time.Second, 0)
	step(run, store.StepTool, "mcp__docs-plugin__search", map[string]string{"query": "api key revocation"},
		map[string]any{"hits": 3}, 4*time.Minute+50*time.Second, time.Second, 0)
	step(run, store.StepTool, "read_file", map[string]string{"path": "internal/users/delete.go"}, map[string]any{"lines": 64}, 5*time.Minute, time.Second, 0)
	step(run, store.StepTool, "edit_file", map[string]string{"path": "internal/users/delete.go", "purpose": "revoke the keys in the transaction"},
		map[string]any{"path": "internal/users/delete.go", "replaced": 1}, 6*time.Minute, time.Second, 0)
	step(run, store.StepExec, "exec", map[string]string{"command": "go test ./internal/users/"},
		map[string]any{"exit_code": 0, "stdout": "ok  \texample.com/acme/api/internal/users\t0.412s"}, 9*time.Minute, 20*time.Second, 0)
	step("", store.StepMerge, "merge policy", map[string]any{"mode": "draft_only", "files": 3, "added": 36, "removed": 1},
		map[string]any{"decision": map[string]string{"action": "draft_pr", "reason": "draft pull requests only"}}, 13*time.Minute, time.Second, 0)
	_ = st.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "session.start", Target: repo, At: start})
	return nil
}
