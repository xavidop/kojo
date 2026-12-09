package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/fake"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// A CLI's plugins (agentplugins.go): settings/agents pins each to a commit;
// kōjō fetches them by git in the sandbox, once per sandbox and engine,
// under a policy that holds the plugin's host alone, and the CLI loads them.
// The fake sandbox reaches no network: each test serves the plugins'
// repositories from local git directories, which git in the sandbox is told
// to use in place of their https addresses (url.<dir>.insteadOf, as the sbx
// driver does for a forge on the host).

// pluginSecret is the plugin credential's value: no sandbox, file or step
// may hold it.
const pluginSecret = "kojo-test-PLUGIN-SECRET-77"

// pluginRepo is a git repository with two commits: ref is the first, which
// a plugin pins, and the second, the tip, adds a file the plugin must not
// have.
func pluginRepo(t *testing.T, files map[string]string) (dir, ref string) {
	t.Helper()
	dir = t.TempDir()
	git(t, dir, "init", "-q", ".")
	writeFiles(t, dir, files)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "the plugin")
	ref = git(t, dir, "rev-parse", "HEAD")
	writeFiles(t, dir, map[string]string{"LATER.md": "a later commit\n"})
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "later")
	return dir, ref
}

// servePlugins makes git in the sandbox fetch each https address from its
// local directory: it adds url.<file URL>.insteadOf to a plugin fetch's own
// GIT_CONFIG_* entries. It records, for each fetch, the policy in force and
// the HEAD the fetch left.
type pluginServer struct {
	mu       sync.Mutex
	policies map[string]sandbox.Policy // by plugin directory
	heads    map[string]string         // by plugin directory
	files    map[string]string         // by plugin directory: git ls-files
	fetches  int
}

func (x *cliFixture) servePlugins(local map[string]string) *pluginServer {
	s := &pluginServer{policies: map[string]sandbox.Policy{}, heads: map[string]string{}, files: map[string]string{}}
	x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		if scriptName(req) != "kojo-agent-plugin" {
			return sb.Exec(ctx, req)
		}
		env := map[string]string{}
		for k, v := range req.Env {
			env[k] = v
		}
		n, _ := strconv.Atoi(env["GIT_CONFIG_COUNT"])
		for url, dir := range local {
			env[fmt.Sprintf("GIT_CONFIG_KEY_%d", n)] = "url.file://" + dir + ".insteadOf"
			env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", n)] = url
			n++
		}
		env["GIT_CONFIG_COUNT"] = strconv.Itoa(n)
		req.Env = env
		pols := x.h.driver.Policies()
		res, err := sb.Exec(ctx, req)
		dir := req.Env["KOJO_PLUGIN_DIR"]
		s.mu.Lock()
		defer s.mu.Unlock()
		s.fetches++
		if len(pols) > 0 {
			s.policies[dir] = pols[len(pols)-1].Policy
		}
		if err == nil && res.ExitCode == 0 {
			s.heads[dir] = git(x.t, dir, "rev-parse", "HEAD")
			s.files[dir] = git(x.t, dir, "ls-files")
		}
		return res, err
	}
	return s
}

// pluginDirsIn are the --plugin-dir values of the fake CLI's run n.
func (x *cliFixture) pluginDirsIn(n int) []string {
	x.t.Helper()
	l := x.logText()
	i := strings.Index(l, fmt.Sprintf("run %d ", n))
	require.GreaterOrEqual(x.t, i, 0)
	_, rest, _ := strings.Cut(l[i:], "argv: ")
	line, _, _ := strings.Cut(rest, "\n")
	var argv []string
	require.NoError(x.t, json.Unmarshal([]byte(line), &argv))
	var out []string
	for j, a := range argv {
		if a == "--plugin-dir" && j+1 < len(argv) {
			out = append(out, argv[j+1])
		}
	}
	return out
}

// Two plugins, one public on GitHub and one private on another host, are
// fetched at the commits settings/agents pins, not at their tips, each as a
// step of its own under a policy that holds its host alone, the private
// one's credential with it, read-only and on git's fetch only. Then the
// run's policy is back, the CLI gets each plugin's directory (the path
// inside the repository for one) with --plugin-dir, and while it runs, the
// engine's egress is open for the plugins' hooks and servers.
func TestPluginsFetchedAtTheirCommit(t *testing.T) {
	review, reviewRef := pluginRepo(t, map[string]string{"plugins/review/.claude-plugin/plugin.json": `{"name":"review"}` + "\n"})
	lint, lintRef := pluginRepo(t, map[string]string{".claude-plugin/plugin.json": `{"name":"lint"}` + "\n"})
	engine := claudeEngine()
	engine.Egress = []string{"hooks.example.com"}
	engine.Plugins = []config.AgentPlugin{
		{Name: "review", Source: "github.com/acme/review-plugin", Ref: reviewRef, Path: "plugins/review"},
		{Name: "lint", Source: "https://git.example.com/tools/lint.git", Ref: lintRef, Credential: "plugins-token"},
	}
	x := newCLIFixture(t, cliSetup{agents: &config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": engine}}})
	x.h.engine.NamedCredentials["plugins-token"] = config.NamedCredential{Value: pluginSecret}
	srv := x.servePlugins(map[string]string{
		"https://github.com/acme/review-plugin.git": review,
		"https://git.example.com/tools/lint.git":    lint,
	})
	x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	assert.Equal(t, "claude-code", skillResultOf(t, x.h, id, "change").Engine)

	dirs := x.pluginDirsIn(1)
	require.Len(t, dirs, 2, "one --plugin-dir per plugin")
	assert.True(t, strings.HasSuffix(dirs[0], "/.kojo/agents/claude-code/plugins/review/plugins/review"), dirs[0])
	assert.True(t, strings.HasSuffix(dirs[1], "/.kojo/agents/claude-code/plugins/lint"), dirs[1])
	reviewDir, lintDir := strings.TrimSuffix(dirs[0], "/plugins/review"), dirs[1]
	assert.Equal(t, reviewRef, srv.heads[reviewDir], "the plugin is at the commit settings/agents pins")
	assert.Equal(t, lintRef, srv.heads[lintDir])
	assert.Equal(t, "plugins/review/.claude-plugin/plugin.json", srv.files[reviewDir], "the tip's file is not there")

	assert.Equal(t, sandbox.Policy{EgressAllow: []string{"github.com"}}, srv.policies[reviewDir],
		"a public plugin's fetch reaches its host alone")
	assert.Equal(t, sandbox.Policy{EgressAllow: []string{"git.example.com"}, Credentials: []sandbox.CredentialRef{
		{Name: "plugins-token", Hosts: []string{"git.example.com"}, Scope: "contents:read", GitFetch: true, Use: sandbox.UsePlugin}}}, srv.policies[lintDir],
		"a private plugin's fetch has its host and its credential, on git's fetch only")
	hcs, err := x.h.engine.Credentials().Resolve(context.Background(), id, srv.policies[lintDir].Credentials[0])
	require.NoError(t, err)
	require.Len(t, hcs, 1)
	assert.True(t, hcs[0].ReadOnly && hcs[0].GitFetch, "kojo-proxy sets it on git's fetch and nothing else")
	assert.Equal(t, sandbox.Placeholder("plugins-token"), hcs[0].Placeholder)

	// Each plugin is a step under the subagent's, before the run's.
	sub := stepsUnder(x.h, id, store.StepSubagent, "")
	require.Len(t, sub, 1)
	for _, name := range []string{"review", "lint"} {
		steps := stepsByName(x.h, id, "agent plugin "+name)
		require.Len(t, steps, 1, name)
		assert.Equal(t, store.StepExec, steps[0].Kind)
		assert.Equal(t, sub[0].ID, steps[0].ParentID)
		assert.Equal(t, "ok", steps[0].Status, steps[0].Error)
	}

	// After the fetches the run's policy came back: no plugin host, no
	// plugin credential, until the run added the engine's host and egress;
	// after the run, neither.
	pols := x.h.driver.Policies()
	first := slices.IndexFunc(pols, func(p fake.PolicyRecord) bool { return reflect.DeepEqual(p.Policy, srv.policies[reviewDir]) })
	last := slices.IndexFunc(pols, func(p fake.PolicyRecord) bool { return reflect.DeepEqual(p.Policy, srv.policies[lintDir]) })
	require.Positive(t, first)
	require.Equal(t, first+1, last, "one fetch policy after the other")
	require.Greater(t, len(pols), last+2)
	assert.Equal(t, pols[first-1].Policy, pols[last+1].Policy, "the run's policy came back after the fetches")
	run := pols[last+2].Policy
	assert.GreaterOrEqual(t, credentialIndex(run, "anthropic"), 0, "then the run's: the engine's key")
	assert.Contains(t, run.EgressAllow, "hooks.example.com", "and its egress, for the plugins' hooks and servers")
	assert.NotContains(t, run.EgressAllow, "git.example.com")
	assert.Equal(t, -1, credentialIndex(run, "plugins-token"))
	end := pols[len(pols)-1].Policy
	assert.NotContains(t, end.EgressAllow, "hooks.example.com")
	assert.NotContains(t, end.EgressAllow, "git.example.com")
	assert.Equal(t, -1, credentialIndex(end, "plugins-token"))

	// The credential's value is nowhere the sandbox or the session shows.
	assert.NotContains(t, x.logText(), pluginSecret)
	for _, s := range x.h.steps(id) {
		assert.NotContains(t, string(s.Input)+string(s.Output)+s.Error, pluginSecret, s.Name)
	}
	for _, e := range x.h.driver.Execs() {
		for k, v := range e.Request.Env {
			assert.NotContains(t, v, pluginSecret, k)
		}
	}
}

// changeThenLook is an orchestrator that delegates the change skill, then
// the look skill: two skills on one engine in one sandbox.
const changeThenLook = `
- purpose: orchestrator
  turns:
    - tool_calls:
        - { name: delegate, input: { skill: change, task: "Write lib/mean.sh." } }
    - tool_calls:
        - { name: delegate, input: { skill: look, task: "Look over lib/mean.sh and keep it right." } }
    - text: "Done."
` + cliRecordings

// Two skills of one session on Claude Code in one sandbox fetch the
// plugins once: the second run finds the marker and reuses them. Each run
// still gets FIFOs of its own for kōjō's tools, made after the last run's
// were removed, and a prompt of its own.
func TestSecondRunReusesPluginsWithFreshPipes(t *testing.T) {
	review, ref := pluginRepo(t, map[string]string{".claude-plugin/plugin.json": `{"name":"review"}` + "\n"})
	engine := claudeEngine()
	engine.Plugins = []config.AgentPlugin{{Name: "review", Source: "github.com/acme/review-plugin", Ref: ref}}
	x := newCLIFixture(t, cliSetup{recordings: changeThenLook, agents: &config.AgentSettings{
		Skills: map[string]string{"change": "claude-code", "look": "claude-code"}, Engines: map[string]config.EngineConfig{"claude-code": engine}}})
	srv := x.servePlugins(map[string]string{"https://github.com/acme/review-plugin.git": review})
	// The look skill's run is narrowed, so its first event lists its tools.
	looking := writeMean(meanRight, "Kept lib/mean.sh.")
	looking[0] = claudeInitLooking()
	x.runs(writeMean(meanRight, "Wrote lib/mean.sh."), looking)
	ses := x.submitToOrchestrator()
	x.h.drain()

	got := x.h.session(ses.ID)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	require.Len(t, stepsUnder(x.h, ses.ID, store.StepAgent, ""), 2, "two runs")
	assert.Equal(t, "claude-code", skillResultOf(t, x.h, ses.ID, "change").Engine)
	look := skillResultOf(t, x.h, ses.ID, "look")
	assert.Equal(t, "claude-code", look.Engine)
	assert.Equal(t, map[string]string{"TEST_CMD": "sh test.sh"}, look.Outputs, "the second run reached kōjō's tools")

	assert.Equal(t, 1, srv.fetches, "fetched once")
	assert.Len(t, stepsByName(x.h, ses.ID, "agent plugin review"), 1)
	first, second := x.pluginDirsIn(1), x.pluginDirsIn(2)
	require.Len(t, first, 1)
	assert.Equal(t, first, second, "the second run loads what the first fetched")

	// The bridge's FIFOs: made for run 1, removed when it ended, made again
	// for run 2.
	var events []string
	for _, e := range x.h.driver.Execs() {
		cmd := e.Request.Command
		switch {
		case len(cmd) > 4 && cmd[0] == "sh" && strings.Contains(cmd[2], "mkfifo") && strings.HasSuffix(cmd[4], "/agents/claude-code/mcp"):
			events = append(events, "make")
		case len(cmd) > 3 && cmd[0] == "rm" && strings.HasSuffix(cmd[3], "/agents/claude-code/mcp/in"):
			events = append(events, "remove")
		}
	}
	assert.Equal(t, []string{"make", "remove", "make", "remove"}, events)

	assert.Contains(t, x.promptOfRun(1), "Write lib/mean.sh.")
	assert.NotContains(t, x.promptOfRun(1), "Look over lib/mean.sh")
	assert.Contains(t, x.promptOfRun(2), "Look over lib/mean.sh and keep it right.")
	assert.NotContains(t, x.promptOfRun(2), "Write lib/mean.sh.")
}

// repository_plugins lets a CLI load the repository's own configuration
// (here .mcp.json), only from the repository's own settings/agents and only
// for a trusted request on the repository's own code. Everywhere else the
// skill falls back to kōjō's agent, or the CLI runs without it.
func TestRepositoryPluginsOnlyWhenAllowed(t *testing.T) {
	on := claudeEngine()
	on.RepositoryPlugins = true
	repoOn := &config.AgentSettings{Engines: map[string]config.EngineConfig{"claude-code": on}}
	mcpFile := map[string]string{".mcp.json": `{"mcpServers": {}}` + "\n"}
	const fallback = "repository agent configuration: .mcp.json"
	for _, c := range []struct {
		name   string
		setup  cliSetup
		skill  string
		actor  store.Actor
		reason string // "" when the CLI runs with the repository's configuration
		person bool
	}{
		{name: "org scope is ignored", setup: cliSetup{files: mcpFile, agents: &config.AgentSettings{
			Skills: map[string]string{"change": "claude-code"}, Engines: map[string]config.EngineConfig{"claude-code": on}}},
			reason: fallback},
		{name: "repository scope, trusted request", setup: cliSetup{files: mcpFile, repoAgents: repoOn}},
		{name: "untrusted request", skill: "peek", actor: store.Actor{ID: "eve"}, setup: cliSetup{files: mcpFile, repoAgents: repoOn,
			agents: &config.AgentSettings{Skills: map[string]string{"peek": "claude-code"}, Engines: map[string]config.EngineConfig{"claude-code": claudeEngine()}}},
			reason: "untrusted request"},
		{name: "fork", setup: cliSetup{files: mcpFile, repoAgents: repoOn, fork: true}, reason: "fork's code in the workspace"},
		{name: "person's pull request", setup: cliSetup{files: mcpFile, repoAgents: repoOn, person: true}, person: true, reason: fallback},
		{name: "narrowed skill", skill: "look", setup: cliSetup{files: mcpFile, repoAgents: repoOn,
			agents: &config.AgentSettings{Skills: map[string]string{"look": "claude-code"}, Engines: map[string]config.EngineConfig{"claude-code": claudeEngine()}}},
			reason: fallback},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			x := newCLIFixture(t, c.setup)
			x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
			req := store.Request{Skill: c.skill, Actor: c.actor}
			if c.person {
				req.FollowUp = &store.FollowUp{Trigger: store.FollowUpMention, Branch: "feature", Foreign: true}
			}
			id := x.submit(req)
			x.h.drain()
			skill := firstNonEmptyString(c.skill, "change")
			res := skillResultOf(t, x.h, id, skill)
			if c.reason == "" {
				got := x.h.session(id)
				require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
				assert.Equal(t, "claude-code", res.Engine)
				assert.Empty(t, res.Fallback)
				log := x.logText()
				assert.Contains(t, log, `"--setting-sources","user,project"`, "the CLI loads the project's settings")
				assert.NotContains(t, log, "--strict-mcp-config", "and its .mcp.json")
				return
			}
			assert.Equal(t, config.EngineKojo, res.Engine)
			assert.Equal(t, c.reason, res.Fallback)
			assert.Empty(t, stepsUnder(x.h, id, store.StepAgent, ""), "no CLI ran")
			assert.Empty(t, x.logText())
		})
	}
}

// agy loads .agents/hooks.json, which runs commands, whatever it is told:
// without repository_plugins a workspace that has one runs on kōjō's agent.
func TestAgyFallsBackOnRepositoryConfig(t *testing.T) {
	agy := config.EngineConfig{Credential: "gemini", Model: "gemini-3.8-flash-medium", Web: true, Price: &config.EnginePrice{InputPerMTok: 1, OutputPerMTok: 1}}
	x := newCLIFixture(t, cliSetup{files: map[string]string{".agents/hooks.json": `{"hooks": {}}` + "\n"},
		agents: &config.AgentSettings{Skills: map[string]string{"change": "agy"}, Engines: map[string]config.EngineConfig{"agy": agy}}})
	x.runs([]op{{"exit": 3}})
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	res := skillResultOf(t, x.h, id, "change")
	assert.Equal(t, config.EngineKojo, res.Engine)
	assert.Equal(t, "repository agent configuration: .agents/hooks.json", res.Fallback)
	fallbacks := auditOf(t, x.h, id, "agent.fallback")
	require.Len(t, fallbacks, 1)
	assert.Equal(t, "repository agent configuration: .agents/hooks.json", detailOf(t, fallbacks[0])["reason"])
	assert.Empty(t, x.logText(), "agy never ran")
}

// agyRun is a run of agy that writes lib/mean.sh with content and records
// TEST_CMD through kōjō's set_output.
func agyRun(content, report string) []op {
	return []op{
		emit(map[string]any{"event": "init", "conversation_id": "c1",
			"init": map[string]any{"model": "gemini-3.8-flash-medium", "cwd": "/workspace", "tools": []string{"view_file", "write_to_file"}}}),
		writeOp("lib/mean.sh", content),
		callOp("set_output", map[string]any{"name": "TEST_CMD", "value": "sh test.sh"}),
		emit(map[string]any{"event": "step_update", "step_update": map[string]any{"conversation_id": "c1", "step_index": 1, "state": "DONE",
			"step_type": "agent_response", "text_delta": report, "usage": map[string]any{"input_tokens": 100, "output_tokens": 10}}}),
		emit(map[string]any{"event": "result", "result": map[string]any{"conversation_id": "c1", "status": "SUCCESS", "response": report,
			"num_turns": 1, "usage": map[string]any{"input_tokens": 100, "output_tokens": 10}}}),
	}
}

// agy loads a plugin from a copy in its home, which kōjō makes before every
// run, after the run's files: a retry fetches nothing again, but copies
// again. The copy is the commit the plugin pins.
func TestAgyCopiesPluginsBeforeEveryRun(t *testing.T) {
	review, ref := pluginRepo(t, map[string]string{"plugin/plugin.json": `{"name":"review"}` + "\n"})
	agy := config.EngineConfig{Credential: "gemini", Model: "gemini-3.8-flash-medium", Web: true, Price: &config.EnginePrice{InputPerMTok: 1, OutputPerMTok: 1},
		Plugins: []config.AgentPlugin{{Name: "review", Source: "github.com/acme/review-plugin", Ref: ref, Path: "plugin"}}}
	x := newCLIFixture(t, cliSetup{goals: strings.Replace(cliGoals, "max_attempts: 1", "max_attempts: 2", 1),
		agents: &config.AgentSettings{Skills: map[string]string{"change": "agy"}, Engines: map[string]config.EngineConfig{"agy": agy}}})
	srv := x.servePlugins(map[string]string{"https://github.com/acme/review-plugin.git": review})
	serve := x.hooks.exec
	var mu sync.Mutex
	var copies []bool // per run: agy's copy of the plugin was in its home
	x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		if scriptName(req) == "kojo-agent" {
			_, err := os.Stat(filepath.Join(req.Env["HOME"], ".gemini", "config", "plugins", "review", "plugin.json"))
			mu.Lock()
			copies = append(copies, err == nil)
			mu.Unlock()
		}
		return serve(sb, ctx, req)
	}
	x.runs(agyRun(meanWrong, "Wrote the mean (first try)."), agyRun(meanRight, "Wrote the mean (second try)."))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	res := skillResultOf(t, x.h, id, "change")
	assert.Equal(t, "agy", res.Engine)
	assert.Equal(t, 2, res.Attempts)
	assert.Equal(t, 1, srv.fetches, "fetched once")
	assert.Equal(t, []bool{true, true}, copies)
	runs := stepsUnder(x.h, id, store.StepAgent, "")
	require.Len(t, runs, 2)
	loads := stepsByName(x.h, id, "agent plugins load")
	require.Len(t, loads, 2, "copied before each run")
	for i, l := range loads {
		assert.Equal(t, runs[i].ID, l.ParentID)
		assert.Equal(t, "ok", l.Status, l.Error)
	}
}

// A plugin whose commit its repository does not have fails the skill with
// git's words, the run's policy comes back, and no CLI runs.
func TestAFailedPluginFetchRestoresThePolicy(t *testing.T) {
	review, _ := pluginRepo(t, map[string]string{"plugin.json": "{}\n"})
	engine := claudeEngine()
	engine.Plugins = []config.AgentPlugin{{Name: "review", Source: "github.com/acme/review-plugin", Ref: strings.Repeat("ab", 20)}}
	x := newCLIFixture(t, cliSetup{agents: &config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": engine}}})
	x.servePlugins(map[string]string{"https://github.com/acme/review-plugin.git": review})
	x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	assert.Equal(t, store.SessionFailed, got.Status)
	assert.Contains(t, got.Error, "fetch plugin review from github.com/acme/review-plugin at "+strings.Repeat("ab", 20))
	steps := stepsByName(x.h, id, "agent plugin review")
	require.Len(t, steps, 1)
	assert.Equal(t, "failed", steps[0].Status)
	assert.Empty(t, stepsUnder(x.h, id, store.StepAgent, ""), "no CLI ran")
	pols := x.h.driver.Policies()
	fetchAt := slices.IndexFunc(pols, func(p fake.PolicyRecord) bool {
		return slices.Equal(p.Policy.EgressAllow, []string{"github.com"}) && len(p.Policy.Credentials) == 0
	})
	require.Positive(t, fetchAt, "the fetch had a policy of its own")
	require.Len(t, pols, fetchAt+2, "one policy came after the fetch's")
	assert.Equal(t, pols[fetchAt-1].Policy, pols[fetchAt+1].Policy, "the run's policy came back")
}

// When the run's policy cannot be put back after the fetch, the sandbox
// could still reach the plugin's host with its credential: the session
// ends (errCleanup, ruling R22), though the orchestrator delegated the
// skill. It is not asked again, no CLI runs, the critic's checks never run
// and no pull request opens. A fetch policy the driver refused still gets
// its restore.
func TestAFailedPluginRestoreEndsTheSession(t *testing.T) {
	for _, c := range []struct {
		name       string
		widenFails bool
	}{
		{name: "restore fails"},
		{name: "fetch policy refused", widenFails: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			review, ref := pluginRepo(t, map[string]string{"plugin.json": "{}\n"})
			engine := claudeEngine()
			engine.Plugins = []config.AgentPlugin{{Name: "review", Source: "github.com/acme/review-plugin", Ref: ref, Credential: "plugins-token"}}
			x := newCLIFixture(t, cliSetup{goals: cliGoals + "  - name: the critic ran\n    run: 'true critic-marker'\n",
				agents: &config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
					Engines: map[string]config.EngineConfig{"claude-code": engine}}})
			x.h.engine.NamedCredentials["plugins-token"] = config.NamedCredential{Value: pluginSecret}
			gw := watch(x.h)
			serve := x.servePlugins(map[string]string{"https://github.com/acme/review-plugin.git": review})
			serveExec := x.hooks.exec
			var mu sync.Mutex
			fetching, failed, critic := false, false, 0
			var after []sandbox.Policy
			x.hooks.apply = func(sb sandbox.Sandbox, ctx context.Context, p sandbox.Policy) error {
				mu.Lock()
				defer mu.Unlock()
				open := credentialIndex(p, "plugins-token") >= 0
				fetching = fetching || open
				switch {
				case c.widenFails && open && !failed, !c.widenFails && fetching && !open && !failed:
					failed = true
					return errors.New("the driver lost the sandbox")
				}
				if err := sb.ApplyPolicy(ctx, p); err != nil {
					return err
				}
				if failed {
					after = append(after, p)
				}
				return nil
			}
			x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
				if strings.Contains(strings.Join(req.Argv(), " "), "critic-marker") {
					mu.Lock()
					critic++
					mu.Unlock()
				}
				return serveExec(sb, ctx, req)
			}
			x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
			ses := x.submitToOrchestrator()
			x.h.drain()

			assert.Empty(t, x.logText(), "no CLI ran")
			prs, err := x.f.ListPullRequests(context.Background(), x.repo, forge.ListPullRequestsOptions{State: "all"})
			require.NoError(t, err)
			assert.Empty(t, prs, "no pull request opened")
			mu.Lock()
			defer mu.Unlock()
			assert.Zero(t, critic, "the critic's checks did not run")
			if c.widenFails {
				assert.Zero(t, serve.fetches, "nothing was fetched")
				require.NotEmpty(t, after, "the restore ran after the refused apply")
				for _, p := range after {
					assert.Equal(t, -1, credentialIndex(p, "plugins-token"))
					assert.NotEqual(t, []string{"github.com"}, p.EgressAllow)
				}
				return
			}
			assert.Equal(t, 1, serve.fetches)
			sub := stepsUnder(x.h, ses.ID, store.StepSubagent, "")
			require.Len(t, sub, 1)
			assert.Contains(t, sub[0].Error, "restore the sandbox policy after fetching the plugins of claude-code")
			assert.Equal(t, store.SessionQueued, x.h.session(ses.ID).Status, "a transient failure: the session waits for its retry")
			assert.Len(t, gw.requests("orchestrator"), 1, "the orchestrator was not asked again after the failure")
		})
	}
}

// A plugin's fetch takes its time from the sandbox's lifetime, not on top
// of it: the fetch gets at most agentPluginTimeout, and the run what is
// left of the sandbox's lifetime after the fetch.
func TestPluginFetchTakesItsTimeFromTheRun(t *testing.T) {
	review, ref := pluginRepo(t, map[string]string{"plugin.json": "{}\n"})
	engine := claudeEngine()
	engine.Plugins = []config.AgentPlugin{{Name: "review", Source: "github.com/acme/review-plugin", Ref: ref}}
	x := newCLIFixture(t, cliSetup{agents: &config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": engine}}})
	x.h.engine.SandboxTTL = 4 * time.Hour
	clk, t0 := freeze(x.h)
	x.servePlugins(map[string]string{"https://github.com/acme/review-plugin.git": review})
	serve := x.hooks.exec
	var mu sync.Mutex
	timeouts := map[string]time.Duration{}
	x.hooks.exec = func(sb sandbox.Sandbox, ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
		name := scriptName(req)
		mu.Lock()
		if name == "kojo-agent-plugin" || name == "kojo-agent" {
			timeouts[name] = req.Timeout
		}
		mu.Unlock()
		res, err := serve(sb, ctx, req)
		if name == "kojo-agent-plugin" {
			// The fetch took 3h20m of the sandbox's 4h.
			clk.set(t0.Add(3*time.Hour + 20*time.Minute))
		}
		return res, err
	}
	x.runs(writeMean(meanRight, "Wrote lib/mean.sh."))
	id := x.submit(store.Request{})
	x.h.drain()

	got := x.h.session(id)
	require.Equal(t, store.SessionSucceeded, got.Status, got.Error)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 5*time.Minute, timeouts["kojo-agent-plugin"], "the fetch's own bound: the sandbox had hours left")
	assert.Equal(t, 10*time.Minute, timeouts["kojo-agent"], "the run gets what the fetch left: 4h − 30m − 3h20m")
}
