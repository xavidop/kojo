// Command dashdev serves the dashboard against an in-memory store filled
// with demo data, with no Postgres, no real forge (an in-memory GitHub holds
// two repositories), no sandbox and no model keys. The MCP servers that sign
// in with OAuth do so at a fake authorization server on 127.0.0.1
// (logins.go), so Connect works.
// It exists to work on the web UI: `go run ./test/dashdev` and open
// http://localhost:8088. Everyone is a local admin (dev mode).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/dashboard"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/internal/surfaces/forge"
	"github.com/xavidop/kojo/internal/surfaces/forge/forgetest"
	"github.com/xavidop/kojo/schemas"
	builtin "github.com/xavidop/kojo/skills"
)

const recordings = `
- purpose: orchestrator
  repeat_last: true
  turns:
    - text: "This is the demo stack: no model is connected, so nothing was delegated."
- purpose: schedule
  repeat_last: true
  turns:
    - json: { name: weekly-dependency-review, cron: "0 9 * * 1", skill: dependency-review, prompt: "Apply safe upgrades." }
- purpose: lessons
  repeat_last: true
  turns:
    - json: { lessons: [], reason: "The demo stack has no model: nothing is learned." }
- purpose: improve
  repeat_last: true
  turns:
    - json: { propose: false, summary: "", skill_md: "", goals_yaml: "", changes: [], reason: "The demo stack has no model: nothing is proposed." }
`

// noAgents leaves settings/agents and settings/mcp unwritten, with no MCP
// login, secrets key or credential. kōjō does not seed them, so this is how
// their pages look on a new install.
var noAgents bool

func main() {
	listen := flag.String("listen", "localhost:8088", "address to serve the dashboard on")
	flag.BoolVar(&noAgents, "no-agents", false, "leave settings/agents, settings/mcp and the MCP logins unwritten, as on a new install")
	flag.Parse()
	if err := run(*listen); err != nil {
		fmt.Fprintln(os.Stderr, "dashdev:", err)
		os.Exit(1)
	}
}

func run(listen string) error {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	dir, err := os.MkdirTemp("", "kojo-dashdev-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.WriteFile(filepath.Join(dir, "demo.yaml"), []byte(recordings), 0o644); err != nil {
		return err
	}
	price := &config.Price{InputPerMTok: 3, OutputPerMTok: 15}
	boot := &config.Boot{Dev: true,
		Server:  config.Server{PublicURL: "http://" + listen, Auth: config.Auth{Admins: []string{"dev@localhost"}, SessionSecret: demoSessionSecret}},
		Models:  config.Models{Recordings: dir, Tiers: map[string]config.Tier{"fast": {Provider: "mock", Model: "replay", Price: price}, "strong": {Provider: "mock", Model: "replay", Price: price}}, Budgets: config.Budgets{PerSessionUSD: 10, PerDayUSD: 200}},
		Sandbox: config.Sandbox{Driver: config.DriverFake},
		Seed:    config.Seed{Activation: config.Activation{RequireEval: true, MinEvalPassRate: 0.7}},
	}
	boot.ApplyDefaults()
	var demo *loginDemo
	if !noAgents {
		if demo, err = startLogins(boot); err != nil {
			return err
		}
		defer demo.Close()
	}
	gw, err := models.New(ctx, models.Options{Config: boot.Models, Logger: log, Getenv: func(string) string { return "" }})
	if err != nil {
		return err
	}
	st := memory.New()
	cfg := config.NewManager(st, log)
	if err := cfg.Load(ctx); err != nil {
		return err
	}
	if err := cfg.Seed(ctx, boot, []string{"github.com"}); err != nil {
		return err
	}
	// An in-memory GitHub with github/acme/api and github/acme/web, for the
	// settings a repository keeps in .factory/ (factory.go).
	github := forgetest.New("github")
	forges := map[string]forge.Forge{"github": github}
	resolver, err := skills.NewResolver(builtin.FS, cfg, func(name string) (skills.RepoReader, bool) {
		f, ok := forges[name]
		return f, ok
	})
	if err != nil {
		return err
	}
	engine := &core.Engine{Store: st, Config: cfg, Skills: resolver, Models: gw, Driver: fake.New(), DefaultImage: "demo:image",
		Forges: forges, PublicURL: boot.Server.PublicURL, Log: log}
	if err := seed(ctx, st, cfg); err != nil {
		return err
	}
	if err := seedFactory(ctx, engine, st, cfg, github); err != nil {
		return err
	}
	// After the factory's: it needs the in-memory GitHub and the engine,
	// which approves two of its proposals.
	if err := seedKnowledge(ctx, engine, st, cfg, github); err != nil {
		return err
	}
	// One resolver of named credentials and MCP logins, as a server has:
	// the dashboard's routes and the stand-in for the tool list use it.
	logins, err := mcplogin.FromBoot(boot, st, log)
	if err != nil {
		return err
	}
	if demo != nil {
		if err := demo.seed(ctx, cfg, st, logins); err != nil {
			return err
		}
	}
	go func() { _ = cfg.Run(ctx) }()
	// The engine's workers are not started: the seeded sessions stay as they
	// are, and sessions created from the UI stay queued.

	dash, err := dashboard.New(ctx, dashboard.Deps{Boot: boot, Store: st, Config: cfg, Skills: resolver, Engine: engine, Models: gw,
		Forges: forges, History: demoHistory{st: st}, Log: log, Version: "dev", Schemas: schemas.All(), Logins: logins,
		Doctor: func(context.Context, bool) any {
			return map[string]any{"ok": false, "checks": []map[string]string{
				{"name": "database", "status": "ok", "detail": "in-memory demo store"},
				{"name": "sandbox isolation", "status": "fail", "detail": "the fake driver does not isolate anything"},
				{"name": "budgets", "status": "warn", "detail": "tier prices are demo values"},
			}}
		}})
	if err != nil {
		return err
	}
	log.Info("dashboard demo", "url", "http://"+listen)
	handler, err := fakeAgentAPI(dash.Handler(), cfg, boot, logins, demo)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	// Stop on Ctrl-C and on SIGTERM, so a script can stop it cleanly.
	sigctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-sigctx.Done()
		_ = srv.Close()
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func raw(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

// seed fills the store with a plausible week of activity.
func seed(ctx context.Context, st store.Store, cfg *config.Manager) error {
	repo := "github/acme/api"
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjRepos, config.Repos{Repos: map[string]config.RepoEntry{
		repo: {Enabled: true, Auto: map[string]config.SkillList{"pr_opened": {"review-pr", "write-tests", "docs-sync"}}, Linked: []string{"github/acme/web"},
			Alerts: []config.AlertSource{{Source: config.AlertSentry, Project: "api", Environment: "production", Notify: "C0ENG"}}},
		"github/acme/web": {Enabled: true,
			Alerts:   []config.AlertSource{{Source: config.AlertDatadog, Project: "web-ssr", Environment: "prod"}},
			FollowUp: &config.PRFollowUp{Checks: true, DefaultBranch: true, Label: "kojo:fixup"}},
		"github/acme/docs": {Enabled: false},
	}}, "dev@localhost", "enable the demo repositories"); err != nil {
		return err
	}
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjSchedules, config.Schedules{Schedules: []config.Schedule{
		{Name: "daily-digest", Cron: "0 8 * * 1-5", Timezone: "Europe/Madrid", Skill: "daily-digest", Notify: "C0ENG"},
		{Name: "dependency-review", Cron: "0 9 * * 1", Skill: "dependency-review", Repos: []string{repo}},
	}}, "dev@localhost", "weekday digest and weekly dependency review"); err != nil {
		return err
	}
	// Two revisions of the models object, so history and rollback have content.
	snap := cfg.Snapshot("")
	m := snap.Models
	m.Budgets.PerDayUSD = 150
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjModels, m, "ana@acme.test", "lower the daily cap"); err != nil {
		return err
	}

	// A session waiting for the go-ahead on its plan (plan.go). It is
	// seeded first: it is claimed and released to wait like a real one.
	if err := seedPlan(ctx, st, cfg, repo); err != nil {
		return err
	}
	if !noAgents {
		if err := seedAgents(ctx, cfg); err != nil {
			return err
		}
	}

	type demo struct {
		title, kind, surface, skill string
		number                      int
		status                      store.SessionStatus
		passed                      bool
		outcome                     string
		cost                        float64
		age                         time.Duration
	}
	for _, d := range []demo{
		{"Pagination returns duplicates on the last page", "mention", "github", "", 412, store.SessionSucceeded, true, "draft_pr_opened", 1.84, 26 * time.Hour},
		{"Add role filter to GET /users", "mention", "github", "build-feature", 415, store.SessionSucceeded, true, "draft_pr_opened", 3.12, 20 * time.Hour},
		{"Token refresh races with logout", "mention", "github", "", 409, store.SessionFailed, false, "failed_with_report", 4.02, 12 * time.Hour},
		{"Scheduled: dependency-review", "schedule", "schedule", "dependency-review", 0, store.SessionSucceeded, true, "draft_pr_opened", 0.96, 8 * time.Hour},
		{"Review: bump pgx to v5.13", "pr_opened", "github", "review-pr", 418, store.SessionSucceeded, true, "answered", 0.41, 3 * time.Hour},
		{"can you check why the nightly is red?", "chat", "slack", "", 0, store.SessionWaiting, true, "", 0.77, 40 * time.Minute},
		{"Export the user list as CSV", "mention", "github", "build-feature", 421, store.SessionRunning, true, "", 1.12, 9 * time.Minute},
		{"Scheduled: daily-digest", "schedule", "schedule", "daily-digest", 0, store.SessionRunning, true, "", 0.05, 2 * time.Minute},
	} {
		// A mention or a chat message is ana's: her sessions count against
		// her limits (settings/limits people), as intake records them.
		person := ""
		if d.kind == store.KindMention || d.kind == store.KindChat {
			person = "ana@acme.test"
		}
		ses, err := st.Enqueue(ctx, store.Request{Surface: d.surface, Kind: d.kind, Repo: repo, Number: d.number, Title: d.title,
			Text: d.title, Skill: d.skill, Actor: store.Actor{ID: "ana", Trusted: true}, Person: person})
		if err != nil {
			return err
		}
		start := time.Now().Add(-d.age)
		ses.Status, ses.CostUSD, ses.TokensIn, ses.TokensOut = d.status, d.cost, int64(d.cost*180000), int64(d.cost*9000)
		ses.StartedAt = start
		ses.Revisions = snap.Revisions
		if d.status.Terminal() {
			ses.EndedAt = start.Add(time.Duration(4+d.cost*3) * time.Minute)
		}
		if d.outcome != "" {
			ses.Result = &store.SessionResult{Outcome: d.outcome, Passed: d.passed,
				Summary: "The last page was computed from the unfiltered count. The query now counts with the same filter, and a regression test covers a filtered final page.",
				Report:  "✅ **reproduce-bug** — 1 attempt(s), 1 file(s) changed (+24 −0)\n  - check `reproduction fails before the fix`: passed\n✅ **fix-bug** — 2 attempt(s), 2 file(s) changed (+9 −3)\n  - check `reproduction passes`: passed\n  - check `package tests pass`: passed",
				Risk:    &store.Risk{Score: 0.24, Level: "low", Reasons: []string{"33 changed lines"}}}
			if d.outcome != "answered" {
				ses.Result.PRURL, ses.Result.PRNumber, ses.Result.Branch = "https://github.com/acme/api/pull/"+fmt.Sprint(d.number+7), d.number+7, "kojo/pagination-duplicates"
			}
			if d.skill == "build-feature" {
				// A change across the linked web client: one pull request per repository.
				ses.Result.Branch = "kojo/role-filter-users"
				ses.Result.Summary = "GET /users takes a role filter, validated against the known roles, and the users page of the web client has a role selector that uses it. Tests cover both."
				ses.Result.Report = "✅ **build-feature** — 2 attempt(s), 7 file(s) changed (+148 −9) in 2 repositories\n  - check `api tests`: passed\n  - check `web tests`: passed"
				ses.Result.PullRequests = []store.PullRequestLink{
					{Repo: repo, Number: d.number + 7, URL: "https://github.com/acme/api/pull/" + fmt.Sprint(d.number+7), Branch: ses.Result.Branch, Draft: true},
					{Repo: "github/acme/web", Number: 233, URL: "https://github.com/acme/web/pull/233", Branch: ses.Result.Branch, Draft: true},
				}
				ses.Result.Risk = &store.Risk{Score: 0.5, Level: "medium", Reasons: []string{
					"the change spans 2 repositories, and merges cannot be made atomic across repositories: kōjō does not merge it",
					"157 changed lines"}}
			}
			if !d.passed {
				ses.Error = "the goal critic did not accept the result"
				ses.Result.Report = "✅ **reproduce-bug** — 1 attempt(s)\n❌ **fix-bug** — 3 attempt(s), 4 file(s) changed (+61 −12)\n  - check `reproduction passes`: failed (exit 1)\n  - unmet: check \"reproduction passes\" failed (exit 1)"
				ses.Result.Risk = &store.Risk{Score: 1, Level: "high", Reasons: []string{"the goal critic did not accept the result", "touches sensitive paths: internal/auth/session.go"}}
			}
		}
		if err := st.UpdateSession(ctx, ses); err != nil {
			return err
		}
		// A replayable trace for each session.
		add := func(parent string, kind store.StepKind, name, status string, in, out any, offset time.Duration, cost float64) string {
			s := &store.Step{SessionID: ses.ID, ParentID: parent, Kind: kind, Name: name, Status: status, Input: raw(in), Output: raw(out),
				StartedAt: start.Add(offset), EndedAt: start.Add(offset + 20*time.Second), CostUSD: cost}
			if cost > 0 {
				s.Model, s.TokensIn, s.TokensOut = "anthropic/claude-opus-5-5", int64(cost*150000), int64(cost*8000)
			}
			_ = st.AppendStep(ctx, s)
			return s.ID
		}
		add("", store.StepOrchestrator, "orchestrator", "ok", map[string]any{"tier": "strong", "messages": 1},
			map[string]any{"text": "A reproduction first, then the fix.", "tool_calls": []map[string]any{{"name": "delegate", "input": map[string]string{"skill": "reproduce-bug", "task": "Reproduce issue #412"}}}}, 0, 0.08)
		sub := add("", store.StepSubagent, "reproduce-bug", "ok", map[string]any{"task": "Reproduce issue #412: the last page repeats items.", "layer": "builtin", "tier": "strong"},
			map[string]any{"skill": "reproduce-bug", "passed": true, "attempts": 1, "summary": "Added TestListLastPageFiltered; it fails with 3 duplicated IDs."}, 30*time.Second, 0)
		add(sub, store.StepSandbox, "create sandbox", "ok", map[string]any{"driver": "k8s", "image": "ghcr.io/xavidop/kojo-toolchain:latest", "egress": []string{"proxy.golang.org", "github.com"}}, map[string]any{"sandbox": "kojo-7f3a", "seconds": 1.8}, 31*time.Second, 0)
		add(sub, store.StepModel, "subagent:reproduce-bug", "ok", map[string]any{"tier": "strong", "messages": 1}, map[string]any{"text": "", "tool_calls": []map[string]any{{"name": "search", "input": map[string]string{"pattern": "func List"}}}}, 40*time.Second, 0.21)
		add(sub, store.StepTool, "search", "ok", map[string]string{"pattern": "func List"}, map[string]any{"matches": 2, "lines": []string{"internal/users/list.go:41:func List(ctx context.Context, f Filter) (Page, error) {"}}, 55*time.Second, 0)
		add(sub, store.StepModel, "subagent:reproduce-bug", "ok", map[string]any{"tier": "strong", "messages": 3}, map[string]any{"text": "", "tool_calls": []map[string]any{{"name": "write_file", "input": map[string]string{"path": "internal/users/list_test.go"}}}}, 60*time.Second, 0.18)
		writeTest := add(sub, store.StepTool, "write_file", "ok", map[string]string{"path": "internal/users/list_test.go", "purpose": "a test that walks every page of a filtered list"}, map[string]any{"path": "internal/users/list_test.go", "bytes": 2210}, 70*time.Second, 0)
		add(sub, store.StepExec, "exec", "ok", map[string]string{"command": "go test ./internal/users/ -run TestListLastPageFiltered"}, map[string]any{"exit_code": 1, "stdout": "--- FAIL: TestListLastPageFiltered (0.01s)\n    list_test.go:88: duplicated ids: [41 42 43]\nFAIL", "stderr": "", "seconds": 4}, 80*time.Second, 0)
		crit := add(sub, store.StepCritic, "goal critic", "ok", map[string]any{"skill": "reproduce-bug", "checks": 1, "judge": true}, map[string]any{"passed": true, "checks": []map[string]any{{"name": "reproduction fails before the fix", "passed": true, "exit_code": 1}}}, 110*time.Second, 0)
		add(crit, store.StepExec, "check: reproduction fails before the fix", "ok", map[string]any{"command": "go test ./internal/users/ -run TestListLastPageFiltered", "expect_failure": true}, map[string]any{"name": "reproduction fails before the fix", "passed": true, "exit_code": 1}, 111*time.Second, 0)
		fix := add("", store.StepSubagent, "fix-bug", "ok", map[string]any{"task": "Fix issue #412 so that TestListLastPageFiltered passes.", "layer": "builtin", "tier": "strong"},
			map[string]any{"skill": "fix-bug", "passed": true, "attempts": 1, "summary": "List counts with the page's filter and rounds the last page up."}, 120*time.Second, 0)
		add(fix, store.StepModel, "subagent:fix-bug", "ok", map[string]any{"tier": "strong", "messages": 1}, map[string]any{"text": "The count ignores the filter, and the last page is rounded down.", "tool_calls": []map[string]any{{"name": "edit_file", "input": map[string]string{"path": "internal/users/list.go"}}}}, 125*time.Second, 0.24)
		countFix := add(fix, store.StepTool, "edit_file", "ok", map[string]string{"path": "internal/users/list.go", "old_string": "count(ctx, Filter{})", "new_string": "count(ctx, f)", "purpose": "count with the same filter the page uses"}, map[string]any{"path": "internal/users/list.go", "replacements": 1}, 130*time.Second, 0)
		roundUp := add(fix, store.StepTool, "edit_file", "ok", map[string]string{"path": "internal/users/list.go", "old_string": "total / f.PageSize", "new_string": "(total + f.PageSize - 1) / f.PageSize", "purpose": "round the last page up"}, map[string]any{"path": "internal/users/list.go", "replacements": 1}, 140*time.Second, 0)
		add(fix, store.StepModel, "subagent:fix-bug", "ok", map[string]any{"tier": "strong", "messages": 5}, map[string]any{"text": "Say why the division rounds up.", "tool_calls": []map[string]any{{"name": "edit_file", "input": map[string]string{"path": "internal/users/list.go"}}}}, 150*time.Second, 0.12)
		comment := add(fix, store.StepTool, "edit_file", "ok", map[string]string{"path": "internal/users/list.go", "old_string": "\tif f.Page > last {", "new_string": "\t// The last page holds what is left, never a repeat of the one before.\n\tif f.Page > last {"}, map[string]any{"path": "internal/users/list.go", "replacements": 1}, 160*time.Second, 0)
		add(fix, store.StepExec, "exec", "ok", map[string]string{"command": "go test ./internal/users/"}, map[string]any{"exit_code": 0, "stdout": "ok  \texample.com/acme/api/internal/users\t0.412s", "stderr": "", "seconds": 6}, 170*time.Second, 0)
		add(fix, store.StepCritic, "goal critic", "ok", map[string]any{"skill": "fix-bug", "checks": 2, "judge": true}, map[string]any{"passed": true, "checks": []map[string]any{{"name": "reproduction passes", "passed": true, "exit_code": 0}, {"name": "package tests pass", "passed": true, "exit_code": 0}}}, 190*time.Second, 0)
		if d.outcome != "" {
			add("", store.StepMerge, "merge policy", "ok", map[string]any{"mode": "draft_only", "files": 2, "added": 21, "removed": 2}, map[string]any{"decision": map[string]string{"action": "draft_pr", "reason": "draft pull requests only"}}, 4*time.Minute, 0)
		}
		if d.outcome == "draft_pr_opened" && d.passed && d.number > 0 {
			// The change and the step that wrote each block of it.
			ses.Result.Diff, ses.Result.Provenance = demoChange(repo, d.skill == "build-feature", writeTest, countFix, roundUp, comment)
			steps, err := st.ListSteps(ctx, ses.ID)
			if err != nil {
				return err
			}
			for _, s := range steps {
				if ps, ok := ses.Result.Provenance.Steps[s.ID]; ok {
					ps.Seq = s.Seq
					ses.Result.Provenance.Steps[s.ID] = ps
				}
			}
			if err := st.UpdateSession(ctx, ses); err != nil {
				return err
			}
		}
		_ = st.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "session.start", Target: repo, At: start})
		if d.number == 421 {
			if err := seedMessages(ctx, st, ses, start); err != nil {
				return err
			}
		}
		if d.number == 412 {
			if err := seedFollowUps(ctx, st, ses, start); err != nil {
				return err
			}
			if err := markPublic(ctx, st, ses); err != nil {
				return err
			}
		}
		for _, sk := range []string{"reproduce-bug", "fix-bug"} {
			_ = st.AppendAudit(ctx, store.AuditEntry{Actor: "kojo", SessionID: ses.ID, Action: "skill.run", Target: sk, At: start.Add(time.Minute),
				Detail: raw(map[string]any{"passed": d.passed || sk == "reproduce-bug", "attempts": 2})})
		}
	}

	draft := &store.SkillDraft{Scope: store.ScopeOrg, Name: "fix-bug", Author: "ana@acme.test"}
	if b, ok := builtinFiles("fix-bug"); ok {
		draft.Files = b
		draft.Files["SKILL.md"] += "\nAlways add a changelog entry under Unreleased.\n"
	}
	run := &store.EvalRun{Skill: "fix-bug", Status: "done", PassRate: 0.75, CostUSD: 2.4, Author: "ana@acme.test", Models: "strong=anthropic/claude-opus-5-5",
		Started: time.Now().Add(-2 * time.Hour), Ended: time.Now().Add(-110 * time.Minute),
		Cases: []store.EvalCase{{Name: "off-by-one", Passed: true, Attempts: 1, CostUSD: 0.4, Similarity: 0.82}, {Name: "nil-map", Passed: true, Attempts: 2, CostUSD: 0.7, Similarity: 0.61},
			{Name: "timezone", Passed: true, Attempts: 1, CostUSD: 0.5, Similarity: 0.9}, {Name: "race", Passed: false, Attempts: 3, CostUSD: 0.8, Similarity: 0.2, Detail: "check \"package tests pass\" failed (exit 1)"}}}
	if err := st.PutEvalRun(ctx, run); err != nil {
		return err
	}
	draft.EvalRunID = run.ID
	if err := st.PutDraft(ctx, draft); err != nil {
		return err
	}
	// A session a Sentry alert started (alerts.go), and one a Datadog
	// monitor started (datadog.go).
	if err := seedAgentRun(ctx, st, repo, snap.Revisions); err != nil {
		return err
	}
	if err := seedAlert(ctx, st, repo, snap.Revisions); err != nil {
		return err
	}
	if err := seedDatadogAlert(ctx, st, "github/acme/web", snap.Revisions); err != nil {
		return err
	}
	if err := seedWriteTests(ctx, st, repo, snap.Revisions); err != nil {
		return err
	}
	if err := seedHistory(ctx, st); err != nil {
		return err
	}
	if err := seedProposals(ctx, st, cfg, repo); err != nil {
		return err
	}
	if err := seedLimits(ctx, st, cfg); err != nil {
		return err
	}
	if err := seedCampaigns(ctx, st, cfg); err != nil {
		return err
	}
	// Red CI beyond kōjō's own pull requests (redci.go).
	if err := seedRedCI(ctx, st, snap.Revisions); err != nil {
		return err
	}
	for _, m := range []store.Memory{
		{Repo: repo, Topic: "testing", Source: "seed", Content: "Run make test before pushing; integration tests need Docker and are tagged integration."},
		{Repo: repo, Topic: "style", Source: "session:ses_demo", Content: "Errors are wrapped with fmt.Errorf and %w; handlers never log and return."},
		{Topic: "release", Source: "user:ana@acme.test", Content: "Every user-facing change needs a changelog entry under Unreleased."},
	} {
		if err := st.AddMemory(ctx, &m); err != nil {
			return err
		}
	}
	_ = st.UpsertUser(ctx, store.User{Subject: "sub-ana", Email: "ana@acme.test", Name: "Ana"})
	_ = st.UpsertUser(ctx, store.User{Subject: "sub-bo", Email: "bo@acme.test", Name: "Bo"})
	return nil
}

// demoDiff is the change of the pagination fix: list.go counts with the
// filter and rounds the last page up, and list_test.go has the test.
const demoDiff = `diff --git a/internal/users/list.go b/internal/users/list.go
index 3f2a1c4..9b7e0d2 100644
--- a/internal/users/list.go
+++ b/internal/users/list.go
@@ -38,12 +38,13 @@ type Page struct {
 
 // List returns one page of users that match f.
 func List(ctx context.Context, f Filter) (Page, error) {
-	total, err := count(ctx, Filter{})
+	total, err := count(ctx, f)
 	if err != nil {
 		return Page{}, err
 	}
-	last := total / f.PageSize
+	last := (total + f.PageSize - 1) / f.PageSize
+	// The last page holds what is left, never a repeat of the one before.
 	if f.Page > last {
 		return Page{}, ErrNoSuchPage
 	}
 	rows, err := query(ctx, f)
diff --git a/internal/users/list_test.go b/internal/users/list_test.go
index 1d0c2aa..7c41f09 100644
--- a/internal/users/list_test.go
+++ b/internal/users/list_test.go
@@ -72,2 +72,20 @@ func TestListFirstPage(t *testing.T) {
 	require.Len(t, page.Users, 10)
 }
+
+func TestListLastPageFiltered(t *testing.T) {
+	db := seed(t, 43, func(i int) User { return User{ID: i, Role: role(i)} })
+	f := Filter{Role: "admin", PageSize: 10}
+	var seen []int
+	for p := 1; ; p++ {
+		f.Page = p
+		page, err := List(ctx(db), f)
+		if errors.Is(err, ErrNoSuchPage) {
+			break
+		}
+		require.NoError(t, err)
+		for _, u := range page.Users {
+			seen = append(seen, u.ID)
+		}
+	}
+	assert.Equal(t, dedupe(seen), seen, "no user is listed twice")
+}
`

// demoWebDiff is the linked web client's part of the role filter.
const demoWebDiff = `diff --git a/.kojo/linked/web/src/users/RoleSelect.tsx b/.kojo/linked/web/src/users/RoleSelect.tsx
new file mode 100644
index 0000000..5be1e2c
--- /dev/null
+++ b/.kojo/linked/web/src/users/RoleSelect.tsx
@@ -0,0 +1,9 @@
+export function RoleSelect({ value, onChange }: Props) {
+  return (
+    <select value={value} onChange={(e) => onChange(e.target.value)}>
+      <option value="">Any role</option>
+      {ROLES.map((r) => <option key={r} value={r}>{r}</option>)}
+    </select>
+  );
+}
+
`

// demoChange is a demo session's diff and its provenance, by the steps of
// its trace.
func demoChange(repo string, linked bool, writeTest, countFix, roundUp, comment string) (string, *store.Provenance) {
	p := &store.Provenance{
		Repos: []store.RepoProvenance{{Repo: repo, Files: []store.FileProvenance{
			{Path: "internal/users/list.go", Status: "M", Last: comment,
				Added:   []store.LineBlock{{Start: 41, End: 41, Step: countFix}, {Start: 45, End: 45, Step: roundUp}, {Start: 46, End: 46, Step: comment}},
				Removed: []store.LineBlock{{Start: 41, End: 41, Step: countFix}, {Start: 45, End: 45, Step: roundUp}}},
			{Path: "internal/users/list_test.go", Status: "M", Last: writeTest,
				Added: []store.LineBlock{{Start: 74, End: 91, Step: writeTest}}},
		}}},
		Steps: map[string]store.ProvenanceStep{
			writeTest: {Tool: "write_file", Skill: "reproduce-bug", Intent: "a test that walks every page of a filtered list"},
			countFix:  {Tool: "edit_file", Skill: "fix-bug", Intent: "count with the same filter the page uses"},
			roundUp:   {Tool: "edit_file", Skill: "fix-bug", Intent: "round the last page up"},
			comment:   {Tool: "edit_file", Skill: "fix-bug", Intent: "Say why the division rounds up."},
		},
	}
	if !linked {
		return demoDiff, p
	}
	p.Repos = append(p.Repos, store.RepoProvenance{Repo: "github/acme/web", Dir: ".kojo/linked/web", Files: []store.FileProvenance{
		{Path: "src/users/RoleSelect.tsx", Status: "A", Last: roundUp, Added: []store.LineBlock{{Start: 1, End: 9, Step: roundUp}}}}})
	return demoDiff + demoWebDiff, p
}

func builtinFiles(name string) (map[string]string, bool) {
	got, _ := skills.LoadDir(builtin.FS, ".")
	s, ok := got[name]
	if !ok {
		return nil, false
	}
	out := map[string]string{}
	for k, v := range s.Files {
		out[k] = v
	}
	return out, true
}

// seedProposals turns self-improvement on for two skills and leaves one
// proposal ready for review, with its evidence and evals, and one an earlier
// maintainer rejected.
func seedProposals(ctx context.Context, st store.Store, cfg *config.Manager, repo string) error {
	if _, err := cfg.Put(ctx, store.ScopeOrg, config.ObjImprovement, config.ImprovementSettings{Enabled: true,
		Skills: []string{"fix-bug", "review-pr"}, MinEvidence: 3, Notify: "C0ENG"}, "dev@localhost", "propose changes to fix-bug and review-pr"); err != nil {
		return err
	}
	base, ok := builtinFiles("fix-bug")
	if !ok {
		return errors.New("the built-in fix-bug is missing")
	}
	files := map[string]string{}
	for k, v := range base {
		files[k] = v
	}
	files["SKILL.md"] += "\nBefore you finish, run the whole test suite of the module, not only the affected package, when the change touches a shared helper.\n"
	files["goals.yaml"] = strings.Replace(files["goals.yaml"], "max_attempts: 3", "max_attempts: 4", 1)
	failed, err := st.ListSessions(ctx, store.SessionFilter{Status: store.SessionFailed, Limit: 5})
	if err != nil {
		return err
	}
	ses := "ses_demo"
	if len(failed) > 0 {
		ses = failed[0].ID
	}
	now := time.Now().UTC()
	evidence := []store.Evidence{
		{Ref: "E1", Kind: store.EvidenceCritic, SessionID: ses, Repo: repo, At: now.Add(-12 * time.Hour),
			Text: `the goal critic rejected the result after 3 attempt(s): check "package tests pass" failed (exit 1)`},
		{Ref: "E2", Kind: store.EvidenceCritic, SessionID: ses, Repo: repo, At: now.Add(-36 * time.Hour),
			Text: "the goal critic accepted the result on attempt 3, after rejecting the earlier ones: internal/auth tests failed"},
		{Ref: "E3", Kind: store.EvidenceLesson, Repo: repo, Number: 418, URL: "https://github.com/acme/api/pull/418#discussion_r1",
			At: now.Add(-50 * time.Hour), Text: "A change to a shared helper needs the whole module's tests, not only the package's."},
		{Ref: "E4", Kind: store.EvidencePullRequest, Repo: repo, Number: 416, URL: "https://github.com/acme/api/pull/416",
			At: now.Add(-72 * time.Hour), Text: "pull request #416 of github/acme/api was merged only after a person pushed commits to it"},
	}
	// A flag a run of fix-bug raised about the skill itself, and what people
	// said to its sessions: the evidence self-improvement reads besides the
	// critic's verdicts, lessons and pull requests.
	skillFlag := &store.Flag{Scope: store.ScopeOrg, Repo: repo, Skill: "fix-bug", SessionID: ses, RequestKind: store.KindMention, Engine: "kojo",
		Kind: "wrong", About: store.FlagAboutSkill, Subject: "fix-bug", CreatedAt: now.Add(-30 * time.Hour),
		What:       "The instructions say to run the package's tests only; the fix to internal/shared broke two other packages.",
		Correction: "Run go test ./... when a shared helper changes."}
	if err := st.AddFlag(ctx, skillFlag); err != nil {
		return err
	}
	evidence = append(evidence,
		store.Evidence{Ref: "E5", Kind: store.EvidenceFlag, FlagID: skillFlag.ID, SessionID: ses, Repo: repo, At: skillFlag.CreatedAt, Text: skillFlag.What},
		store.Evidence{Ref: "E6", Kind: store.EvidenceMessage, SessionID: ses, Repo: repo, At: now.Add(-29 * time.Hour),
			Text: "Run the whole module's tests: that helper is used everywhere."},
		store.Evidence{Ref: "E7", Kind: store.EvidencePlanRevision, SessionID: ses, Repo: repo, At: now.Add(-60 * time.Hour),
			Text: "Add internal/billing's tests to the plan before you change the helper."},
		store.Evidence{Ref: "E8", Kind: store.EvidenceFollowUp, SessionID: ses, Repo: repo, Number: 431, At: now.Add(-80 * time.Hour),
			Text: "@kojo the billing tests fail now, run them too"},
		store.Evidence{Ref: "E9", Kind: store.EvidenceTrace, SessionID: ses, Repo: repo, At: now.Add(-10 * time.Hour),
			Text: "3 of the last 5 runs tested one package, then failed the goal check \"module tests pass\"."})
	cases := func(race bool) []store.EvalCase {
		return []store.EvalCase{{Name: "off-by-one", Passed: true, Attempts: 1, CostUSD: 0.4, Similarity: 0.82},
			{Name: "nil-map", Passed: true, Attempts: 2, CostUSD: 0.7, Similarity: 0.61},
			{Name: "timezone", Passed: true, Attempts: 1, CostUSD: 0.5, Similarity: 0.9},
			{Name: "race", Passed: race, Attempts: 3, CostUSD: 0.8, Similarity: 0.4}}
	}
	baseline := &store.EvalRun{Skill: "fix-bug", Status: "done", PassRate: 0.75, CostUSD: 2.4, Author: core.BaselineAuthor,
		Models: "strong=anthropic/claude-opus-5-5", Started: now.Add(-3 * time.Hour), Ended: now.Add(-170 * time.Minute), Cases: cases(false)}
	mine := &store.EvalRun{Skill: "fix-bug", Status: "done", PassRate: 1, CostUSD: 2.6, Author: store.ProposalAuthor,
		Models: "strong=anthropic/claude-opus-5-5", Started: now.Add(-3 * time.Hour), Ended: now.Add(-165 * time.Minute), Cases: cases(true)}
	for _, r := range []*store.EvalRun{baseline, mine} {
		if err := st.PutEvalRun(ctx, r); err != nil {
			return err
		}
	}

	// An earlier proposal for review-pr that a maintainer turned down.
	old := &store.Proposal{Scope: store.ScopeOrg, Skill: "review-pr", Status: store.ProposalProposing, Trigger: "schedule"}
	if err := st.PutProposal(ctx, old); err != nil {
		return err
	}
	old.Status, old.Summary, old.DecidedBy, old.Reason, old.ClosedAt = store.ProposalRejected,
		"Ask review-pr to comment on every changed file.", "ana@acme.test", "Too noisy: reviews should stay short.", now.Add(-5*24*time.Hour)
	if err := st.PutProposal(ctx, old); err != nil {
		return err
	}

	p := &store.Proposal{Scope: store.ScopeOrg, Skill: "fix-bug", Status: store.ProposalReady, Trigger: "schedule", BaseFiles: base, Files: files,
		Summary: "Run the whole module's tests when a fix touches a shared helper, and allow one more attempt for it.",
		Rationale: []store.ProposalChange{
			{Change: "Tell the agent to run the whole module's test suite when it changes a shared helper.", Evidence: []string{"E1", "E2", "E3", "E5", "E6", "E9"}},
			{Change: "Raise max_attempts from 3 to 4: the module's suite takes longer to get right.", Evidence: []string{"E2", "E4", "E7", "E8"}},
		},
		Evidence: evidence, Loosens: []string{"max_attempts raised from 3 to 4"}, Measured: true,
		EvalRunID: mine.ID, BaselineRunID: baseline.ID, PassRate: mine.PassRate, BaselinePassRate: baseline.PassRate,
		Note: "The proposal passed 100% of the eval cases; the version in use passes 75%."}
	if err := st.PutProposal(ctx, p); err != nil {
		return err
	}
	d := &store.SkillDraft{Scope: store.ScopeOrg, Name: "fix-bug", Files: files, Author: store.ProposalAuthor, ProposalID: p.ID, EvalRunID: mine.ID}
	if err := st.PutDraft(ctx, d); err != nil {
		return err
	}
	mine.DraftID = d.ID
	if err := st.PutEvalRun(ctx, mine); err != nil {
		return err
	}
	p.DraftID = d.ID
	return st.PutProposal(ctx, p)
}
