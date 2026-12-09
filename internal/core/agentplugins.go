package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/agents"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
)

// A coding-agent CLI's plugins (docs/design.md §17.10, 6). settings/agents
// pins each to a commit of a git repository. kōjō fetches them once per
// sandbox and engine into the agent's home, outside the workspace, the way
// it clones reference repositories: by git in the sandbox, under a policy
// that holds the plugin's host alone and, when the plugin names one, its
// credential, set on git's fetch and nothing else. The CLI loads them from
// there (agents.Adapter.Command, LoadPlugins). Their hooks and servers run
// in the sandbox under the run's policy, which holds the engine's egress
// (enginePolicy).

const (
	// pluginsDir holds the plugins, under the agent's home.
	pluginsDir = "plugins"
	// agentPluginTimeout bounds the fetch of one plugin and each command
	// that loads the plugins; both are also cut to what is left of the
	// sandbox's lifetime.
	agentPluginTimeout = 5 * time.Minute
)

// pluginCheckScript prints "fetched" when the marker $1 exists.
const pluginCheckScript = `[ -f "$1" ] && echo fetched; exit 0`

// pluginClearScript removes every marker in the plugins directory $1
// before a fetch: plugins of another list fetched since a marker was
// written may have replaced that list's directories.
const pluginClearScript = `umask 077; mkdir -p "$1" && rm -f "$1"/.fetched-*`

// pluginMarkScript writes the marker $1 once every plugin is fetched.
const pluginMarkScript = `umask 077; : >"$1"`

// pluginFetchScript fetches one plugin at its commit into a directory of its
// own. The address, the commit and the directory come from the environment,
// never as shell text, though an admin wrote them.
const pluginFetchScript = `set -e
umask 077
rm -rf -- "$KOJO_PLUGIN_DIR"
mkdir -p -- "$KOJO_PLUGIN_DIR"
cd "$KOJO_PLUGIN_DIR"
git init -q .
git fetch -q --depth 1 -- "$KOJO_PLUGIN_URL" "$KOJO_PLUGIN_REF"
git checkout -q --detach FETCH_HEAD
head=$(git rev-parse HEAD)
if [ "$head" != "$KOJO_PLUGIN_REF" ]; then
  echo "the fetch gave commit $head, not $KOJO_PLUGIN_REF" >&2
  exit 1
fi
`

// pluginFetch is what fetching one plugin needs.
type pluginFetch struct {
	plugin config.AgentPlugin
	url    string // what git fetches from
	host   string // the fetch policy's one host (sandbox.EgressHost)
	dir    string // where the repository is checked out
}

// planPlugins checks the engine's plugins again (settings/agents' validation
// did once) and says where each goes under home: <home>/plugins/<name> for
// the checkout, and the plugin's path inside it for the CLI. A name is one
// path segment, so no plugin leaves the plugins directory.
func planPlugins(home string, plugins []config.AgentPlugin) ([]pluginFetch, []agents.PluginDir, error) {
	base := path.Join(home, pluginsDir)
	fetches := make([]pluginFetch, 0, len(plugins))
	dirs := make([]agents.PluginDir, 0, len(plugins))
	for i, p := range plugins {
		if err := p.Validate(); err != nil {
			return nil, nil, fmt.Errorf("plugin %q: %w", p.Name, err)
		}
		for _, q := range plugins[:i] {
			if strings.EqualFold(p.Name, q.Name) {
				return nil, nil, fmt.Errorf("two plugins are named %q", p.Name)
			}
		}
		dir := path.Join(base, p.Name)
		if path.Dir(dir) != base {
			return nil, nil, fmt.Errorf("plugin %q: its name is not one path segment", p.Name)
		}
		load := path.Join(dir, p.Path)
		if load != dir && !strings.HasPrefix(load, dir+"/") {
			return nil, nil, fmt.Errorf("plugin %q: its path %q leaves the plugin's repository", p.Name, p.Path)
		}
		u, err := pluginURL(p.Source)
		if err != nil {
			return nil, nil, fmt.Errorf("plugin %q: %w", p.Name, err)
		}
		fetches = append(fetches, pluginFetch{plugin: p, url: u.String(), host: sandbox.EgressHost(u), dir: dir})
		dirs = append(dirs, agents.PluginDir{Name: p.Name, Dir: load})
	}
	return fetches, dirs, nil
}

// pluginURL is the address git fetches a plugin's source from:
// github.com/<owner>/<repo> is GitHub's https address of that repository.
func pluginURL(source string) (*url.URL, error) {
	s := source
	if rest, ok := strings.CutPrefix(source, "github.com/"); ok {
		s = "https://github.com/" + strings.TrimSuffix(rest, ".git") + ".git"
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return nil, fmt.Errorf("source %q is not an https address of a repository", source)
	}
	return u, nil
}

// onTheForge is the first plugin fetched from a host that reaches the
// repository's forge (forgeDomains). A history eval refuses it: while its
// fetch policy holds that host, anything left running in the sandbox could
// read the fix there.
func onTheForge(cloneURL string, fetches []pluginFetch) (pluginFetch, bool) {
	domains := forgeDomains(cloneURL)
	for _, f := range fetches {
		if slices.ContainsFunc(domains, func(d string) bool { return reaches(f.host, d) }) {
			return f, true
		}
	}
	return pluginFetch{}, false
}

// pluginsMarker is the file that says the plugin list was fetched in a
// sandbox: its name carries the list's hash, so a list changed since (a new
// commit, another plugin) is fetched again.
func pluginsMarker(home string, plugins []config.AgentPlugin) string {
	b, _ := json.Marshal(plugins)
	sum := sha256.Sum256(b)
	return path.Join(home, pluginsDir, ".fetched-"+hex.EncodeToString(sum[:]))
}

// fetchPlugins puts the engine's plugins into the agent's home, home, and
// returns where the CLI finds each. It fetches once per sandbox and engine:
// a marker in the plugins directory (pluginsMarker) says the list is there,
// and a later run, another attempt or another skill on the same engine in
// that sandbox, reuses it. Each plugin is a step of its own. While it is
// fetched, the sandbox reaches the plugin's host alone, with the plugin's
// credential when it names one: read-only and on git's fetch only, so the
// sandbox only ever holds its placeholder. Then the run's policy is put
// back, whatever happened; a restore that fails ends the session
// (errCleanup, ruling R22), as for the install, since the sandbox could
// still reach the plugin's host with its credential.
func (r *run) fetchPlugins(ctx context.Context, parent string, a *agent, ch engineChoice, home string) (dirs []agents.PluginDir, err error) {
	plugins := ch.Cfg.Plugins
	if len(plugins) == 0 {
		return nil, nil
	}
	fetches, dirs, err := planPlugins(home, plugins)
	if err != nil {
		return nil, permanent("the plugins of %s: %v", ch.Name, err)
	}
	if r.historyOf() != nil {
		if f, ok := onTheForge(r.st.CloneURL, fetches); ok {
			return nil, permanent("plugin %s of %s is fetched from %s, which a history eval's sandbox never reaches outside its own fetch: the fix is there", f.plugin.Name, ch.Name, f.host)
		}
	}
	// A credential kojo.yaml refuses for the plugin (unknown, of a type
	// kojo-proxy cannot set, or whose hosts leave out the plugin's) is
	// refused the same way in every sandbox: the session fails once, before
	// any fetch, rather than at the policy, which a retry meets again.
	for _, f := range fetches {
		if c := f.plugin.Credential; c != "" {
			if _, err := r.e.logins().Credential(sandbox.UsePlugin, c, f.host); err != nil {
				if mcplogin.KindOf(err) == mcplogin.NotFound {
					return nil, permanent("plugin %s of %s names the credential %s, which kojo.yaml's credentials do not hold", f.plugin.Name, ch.Name, c)
				}
				return nil, permanent("plugin %s of %s: %s", f.plugin.Name, ch.Name, mcplogin.Message(err))
			}
		}
	}
	marker := pluginsMarker(home, plugins)
	out, err := r.agentScript(ctx, a.sb, pluginCheckScript, "kojo-agent-plugins", marker)
	if err != nil {
		return nil, fmt.Errorf("look for the plugins of %s: %w", ch.Name, err)
	}
	if strings.TrimSpace(out) == "fetched" {
		return dirs, nil
	}
	if _, err := r.agentScript(ctx, a.sb, pluginClearScript, "kojo-agent-plugins", path.Join(home, pluginsDir)); err != nil {
		return nil, fmt.Errorf("prepare the plugins of %s: %w", ch.Name, err)
	}

	// The run's policy comes back whatever happened, a fetch policy the
	// driver applied only part way included.
	defer func() {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentCleanupTimeout)
		defer cancel()
		if perr := a.applyRunPolicy(pctx, nil); perr != nil {
			r.log.Error("put the run's sandbox policy back after fetching plugins", "skill", a.sk.Name, "err", perr)
			cerr := fmt.Errorf("%w: restore the sandbox policy after fetching the plugins of %s: %w", errCleanup, ch.Name, perr)
			if err != nil {
				cerr = fmt.Errorf("%w; the fetch itself: %v", cerr, err)
			}
			dirs, err = nil, cerr
		}
	}()
	for _, f := range fetches {
		if err := r.fetchPlugin(ctx, parent, a, ch, f); err != nil {
			return nil, err
		}
	}
	if _, err := r.agentScript(ctx, a.sb, pluginMarkScript, "kojo-agent-plugins", marker); err != nil {
		return nil, fmt.Errorf("mark the plugins of %s fetched: %w", ch.Name, err)
	}
	return dirs, nil
}

// fetchPlugin fetches one plugin under its own policy: its host, and its
// credential on that host when it names one.
func (r *run) fetchPlugin(ctx context.Context, parent string, a *agent, ch engineChoice, f pluginFetch) (err error) {
	p := f.plugin
	_, done := r.step(ctx, parent, store.StepExec, "agent plugin "+p.Name, map[string]any{"engine": ch.Name, "plugin": p.Name,
		"source": p.Source, "ref": p.Ref, "path": p.Path, "dir": f.dir})
	var out map[string]any
	defer func() { done(out, err) }()
	timeout, err := r.boundedBySandbox(agentPluginTimeout, "fetch the plugins of "+ch.Name)
	if err != nil {
		return err
	}
	pol := sandbox.Policy{EgressAllow: []string{f.host}}
	if p.Credential != "" {
		pol.Credentials = []sandbox.CredentialRef{{Name: p.Credential, Hosts: []string{f.host}, Scope: "contents:read", GitFetch: true,
			Use: sandbox.UsePlugin}}
	}
	if err := a.sb.ApplyPolicy(ctx, pol); err != nil {
		if errors.Is(err, sandbox.ErrCredentialFixed) {
			// The driver gives a sandbox its credentials when it creates
			// it, and a plugin's credential is not one of them: it is for
			// the fetch alone. A new sandbox would refuse it too.
			return permanent("plugin %s of %s names the credential %s, which the %s driver cannot give a sandbox after it is created: fetch the plugin from a source that needs no credential, or use another sandbox driver",
				p.Name, ch.Name, p.Credential, r.e.Driver.Name())
		}
		return fmt.Errorf("apply the sandbox policy for fetching plugin %s: %w", p.Name, err)
	}
	env := maps.Clone(gitEnv)
	env["KOJO_PLUGIN_DIR"], env["KOJO_PLUGIN_URL"], env["KOJO_PLUGIN_REF"] = f.dir, f.url, p.Ref
	res, err := a.sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sh", "-c", pluginFetchScript, "kojo-agent-plugin"}, Env: env,
		Timeout: timeout, MaxOutput: 16 << 10})
	if err != nil {
		return fmt.Errorf("fetch plugin %s: %w", p.Name, err)
	}
	out = map[string]any{"exit": res.ExitCode}
	if msg := strings.TrimSpace(res.Stderr + res.Stdout); msg != "" {
		out["output"] = tail(msg, agentStderrTail)
	}
	switch {
	case res.TimedOut:
		return permanent("fetch plugin %s from %s: it took longer than %s", p.Name, p.Source, timeout.Round(time.Second))
	case res.ExitCode != 0:
		return permanent("fetch plugin %s from %s at %s: exit %d: %s", p.Name, p.Source, p.Ref, res.ExitCode, tail(strings.TrimSpace(res.Stderr+res.Stdout), agentStderrTail))
	}
	return nil
}

// loadPlugins runs the commands that make the CLI load the fetched plugins
// (Codex's marketplace commands, agy's copy into its home). They run before
// every run, after its files are written: those are written again for
// each run, and Codex's config.toml, one of them, is where its plugin
// commands may keep what they register (internal/agents/assumptions.go).
// They change nothing outside the agent's home, so they run under the
// skill's policy.
func (c *cliRun) loadPlugins(cfg agents.Config) (err error) {
	cmds := c.ch.Adapter.LoadPlugins(cfg)
	if len(cmds) == 0 {
		return nil
	}
	r, a := c.r, c.a
	_, done := r.step(c.ctx, c.step, store.StepExec, store.StepPluginsLoad, map[string]any{"engine": c.ch.Name, "commands": cmds})
	var out []map[string]any
	defer func() { done(out, err) }()
	env := maps.Clone(c.ch.Adapter.Env(cfg))
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, r.agentEnv(c.ch))
	for _, cmd := range cmds {
		timeout, err := r.boundedBySandbox(agentPluginTimeout, "load the plugins of "+c.ch.Name)
		if err != nil {
			return err
		}
		res, err := a.sb.Exec(c.ctx, sandbox.ExecRequest{Command: []string{"sh", "-c", agentPath + cmd, "kojo-agent-plugins-load"}, Env: env,
			Timeout: timeout, MaxOutput: 16 << 10})
		if err != nil {
			return fmt.Errorf("load the plugins of %s: %w", c.ch.Name, err)
		}
		out = append(out, map[string]any{"exit": res.ExitCode, "output": tail(res.Stdout+res.Stderr, agentStderrTail)})
		if res.ExitCode != 0 {
			return permanent("load the plugins of %s: exit %d: %s", c.ch.Name, res.ExitCode, tail(strings.TrimSpace(res.Stderr+res.Stdout), agentStderrTail))
		}
	}
	return nil
}

// agentScript runs one of the small scripts about the agent's home, with
// arg as $1, and returns its stdout.
func (r *run) agentScript(ctx context.Context, sb sandbox.Sandbox, script, name, arg string) (string, error) {
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sh", "-c", script, name, arg}, Timeout: agentFileTimeout, MaxOutput: 4096})
	if err == nil && res.ExitCode != 0 {
		err = fmt.Errorf("exit %d: %s", res.ExitCode, clip(strings.TrimSpace(res.Stderr), 300))
	}
	if err != nil {
		return "", err
	}
	return res.Stdout, nil
}

// boundedBySandbox cuts d to what is left of the sandbox's lifetime before
// its margin, so that what runs before a CLI's run (its install, its
// plugins) takes its time from the sandbox's, and fails when none is left.
func (r *run) boundedBySandbox(d time.Duration, what string) (time.Duration, error) {
	if exp := r.sandboxExpiry(); !exp.IsZero() {
		left := exp.Add(-sandboxMargin).Sub(r.e.now())
		if left <= 0 {
			return 0, permanent("the sandbox has no lifetime left (sandbox.ttl − %s) to %s", sandboxMargin, what)
		}
		d = min(d, left)
	}
	return d, nil
}
