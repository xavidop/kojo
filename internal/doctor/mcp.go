package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// mcpProbeTimeout bounds the dial and the tool listing of one server, so a
// hanging server cannot hang doctor.
const mcpProbeTimeout = 20 * time.Second

// checkMCP checks each server of the org's settings/mcp object
// (CheckMCPServer), then each enabled repository's servers that differ from
// the org's, named "mcp <server> <repo>". A server equal to one already
// checked is not dialled again; its result is reused. The servers are
// dialled at the same time (probeEach). Without a configuration to read it
// says that nothing was checked.
func checkMCP(ctx context.Context, d Deps, add func(name, status, format string, a ...any)) {
	if d.Config == nil {
		add("mcp", Skip, "no configuration loaded: the servers of settings/mcp were not checked")
		return
	}
	// An entry is checked with the login of its scope, so two entries alike
	// but for whose login they sign in with are two probes.
	type entry struct {
		srv   config.MCPServer
		scope string
	}
	var entries []probed[entry]
	orgMCP := d.Config.Snapshot("").MCP
	org := orgMCP.Servers
	for _, name := range sortedKeys(org) {
		entries = append(entries, probed[entry]{"mcp " + name, name, entry{org[name], orgMCP.LoginScope(name, "")}})
	}
	for _, id := range enabledRepos(d) {
		mcp := d.Config.Snapshot(id).MCP
		for _, name := range sortedKeys(mcp.Servers) {
			if o, ok := org[name]; ok && reflect.DeepEqual(o, mcp.Servers[name]) {
				continue
			}
			entries = append(entries, probed[entry]{"mcp " + name + " " + id, name, entry{mcp.Servers[name], mcp.LoginScope(name, id)}})
		}
	}
	logins := d.logins()
	probeEach(entries, func(name string, e entry) (string, string) {
		return CheckMCPServer(ctx, MCPProbe{Boot: d.Boot, Logins: logins, Scope: e.scope}, name, e.srv)
	}, add)
}

// MCPProbe is what a probe of a url server needs besides the server: the
// boot configuration (the address guard's private hosts, dev mode), the
// resolver of the server's login, and the scope whose login it signs in
// with (config.MCPSettings.LoginScope). A nil Logins is the resolver of
// Boot, built at each probe; an empty Scope is the organization's.
type MCPProbe struct {
	Boot   *config.Boot
	Logins *mcplogin.Resolver
	Scope  string
}

// logins is p.Logins, or the resolver of p.Boot.
func (p MCPProbe) logins() *mcplogin.Resolver {
	if p.Logins != nil {
		return p.Logins
	}
	return bootLogins(p.Boot, nil)
}

// checkMCPSkills warns about each skill that does not get a server because
// of the server's skills list in settings/mcp (config.MCPSettings.Refused,
// asked as the core asks it, with skills.Skill.MCPSkill): a skill whose
// front matter names a server whose list leaves it out, and a skill from a
// repository's .factory that names, or has a name on the list of, a server
// whose list is the organization's, which covers no such skill. The list is
// a limit, so the skill runs without that server's tools, and only its
// "mcp tools" step says so. The org's skills are looked at with the org's
// servers, named "mcp <server> skill <skill>", then each enabled
// repository's with its own, named with the repository as well; a
// repository's pair is left out when the org's said the same (the skill is
// not the repository's own and the server is the org's). A scope whose
// skills do not resolve is skipped. Never a failure: the server works, and
// leaving a skill out is what a list is for.
func checkMCPSkills(ctx context.Context, d Deps, add func(name, status, format string, a ...any)) {
	if d.Config == nil || d.Skills == nil {
		return
	}
	type pair struct{ server, skill string }
	type found struct {
		pair
		own     bool // the skill is of the repository's layer
		factory bool // config.MCPRefusal.Factory
		named   bool // the skill's front matter names the server
	}
	leftOut := func(repo string, snap *config.Snapshot) (out []found) {
		set, err := d.Skills.Resolve(ctx, repo, snap)
		if err != nil || set == nil {
			return nil
		}
		for _, name := range sortedKeys(set.Skills) {
			sk := set.Skills[name]
			if sk == nil {
				continue
			}
			for _, ref := range snap.MCP.Refused(sk.MCPSkill()) {
				out = append(out, found{pair: pair{ref.Server, sk.Name}, own: sk.Layer == skills.LayerRepo,
					factory: ref.Factory, named: slices.Contains(sk.MCP, ref.Server)})
			}
		}
		slices.SortFunc(out, func(a, b found) int {
			return cmp.Or(strings.Compare(a.server, b.server), strings.Compare(a.skill, b.skill))
		})
		return out
	}
	warn := func(f found, repo string) {
		name := "mcp " + f.server + " skill " + f.skill
		if repo != "" {
			name += " " + repo
		}
		skill, server := clip(f.skill), clip(f.server)
		switch {
		case f.factory && f.named:
			add(name, Warn, "the skill %s comes from the repository's .factory and names the MCP server %s in its front matter, but the server's skills list is in the organization's settings/mcp, which covers no skill from a repository's .factory, whatever its name, so it gets none of the server's tools: an admin writes an entry for %s in the repository's own settings/mcp whose skills name %s, or the skill takes %s out of its mcp list",
				skill, server, server, skill, server)
		case f.factory:
			add(name, Warn, "the skill %s comes from the repository's .factory, and the skills list of the MCP server %s, which names %s, is in the organization's settings/mcp, which covers no skill from a repository's .factory, whatever its name, so it gets none of the server's tools: an admin writes an entry for %s in the repository's own settings/mcp whose skills name %s",
				skill, server, skill, server, skill)
		default:
			add(name, Warn, "the skill %s names the MCP server %s in its front matter, but the server's skills list in settings/mcp does not name the skill, so it gets none of the server's tools: an admin adds %s to the server's skills, or the skill takes %s out of its mcp list",
				skill, server, skill, server)
		}
	}
	org := d.Config.Snapshot("")
	var orgPairs []pair
	for _, f := range leftOut("", org) {
		orgPairs = append(orgPairs, f.pair)
		warn(f, "")
	}
	for _, id := range enabledRepos(d) {
		snap := d.Config.Snapshot(id)
		for _, f := range leftOut(id, snap) {
			if !f.own && slices.Contains(orgPairs, f.pair) && reflect.DeepEqual(org.MCP.Servers[f.server], snap.MCP.Servers[f.server]) {
				continue
			}
			warn(f, id)
		}
	}
}

// CheckMCPServer checks one server. A url server is dialled from this host
// with its login, as a session dials it (mcplogin.Resolver.Server), and its
// tools are listed; a listed tool (not "*") the server does not offer
// fails. A command server runs in a session's sandbox, so it is checked at
// its first use, except that an env credential kojo.yaml does not hold,
// whose type is not for a command server's env, or that is not for the
// variable's hosts fails now, as it would at first use.
// No secret of the login appears in the detail, and the server's own text
// is clipped.
func CheckMCPServer(ctx context.Context, p MCPProbe, name string, srv config.MCPServer) (status, detail string) {
	logins := p.logins()
	if srv.URL == "" {
		for _, n := range sortedKeys(srv.Env) {
			if c := srv.Env[n].Credential; c != "" {
				switch _, err := logins.Credential(sandbox.UseCommandEnv, c, srv.Env[n].Hosts...); {
				case mcplogin.KindOf(err) == mcplogin.NotFound:
					return Fail, fmt.Sprintf("env %s names the credential %s, which kojo.yaml's credentials do not hold", clip(n), clip(c))
				case err != nil:
					// Its type, or a host it is not for.
					return Fail, fmt.Sprintf("env %s: %v", clip(n), err)
				}
			}
		}
		return OK, "a command server runs in the session's sandbox: checked at first use"
	}

	p.Logins = logins
	tools, secrets, failed := listMCPTools(ctx, p, name, srv)
	if failed != "" {
		return Fail, failed
	}
	have := make([]string, 0, len(tools))
	for _, t := range tools {
		have = append(have, t.Name)
	}
	var missing []string
	for _, want := range srv.Tools {
		if want != "*" && !slices.Contains(have, want) {
			missing = append(missing, mcplogin.Redact(clip(want), secrets))
		}
	}
	if len(missing) > 0 {
		return Fail, fmt.Sprintf("the server does not offer %s (it offers %d tools)", strings.Join(missing, ", "), len(have))
	}
	return OK, fmt.Sprintf("connected, %d tools offered", len(have))
}

// ListMCPTools dials a url server from this host with its login, as a
// session dials it (mcplogin.Resolver.Server), and lists its tools. When
// it cannot, tools is nil and failed says why in fixed words: what kind of
// failure it was, never the server's own text, a secret of the login or
// the host of a redirect (the raw error goes to the log, with the login's
// secrets taken out); a login that does not resolve, or whose cloud
// identity does not, is said in the resolver's words (mcplogin.Message).
// srv must be a url server.
func ListMCPTools(ctx context.Context, p MCPProbe, name string, srv config.MCPServer) (tools []mcpclient.Tool, failed string) {
	tools, _, failed = listMCPTools(ctx, p, name, srv)
	return tools, failed
}

// listMCPTools is ListMCPTools that also gives the login's secrets as they
// were at the end, for the caller's own text about the server.
func listMCPTools(ctx context.Context, p MCPProbe, name string, srv config.MCPServer) (tools []mcpclient.Tool, secrets []string, failed string) {
	o := mcpclient.Options{Timeout: min(srv.TimeoutOrDefault(), mcpProbeTimeout)}
	if p.Boot != nil {
		o.PrivateHosts, o.Dev = p.Boot.MCP.PrivateHosts, p.Boot.Dev
	}
	logins := p.logins()
	// The secrets of the credentials the entry names, and of the login once
	// resolved: a cloud identity's token is among them once fetched.
	names := []string{srv.Credential}
	if srv.OAuth != nil {
		names = append(names, srv.OAuth.Client)
	}
	var login *mcplogin.Login
	secretsNow := func() []string {
		return append(logins.Secrets(names...), login.Secrets()...)
	}
	// What the address itself holds besides the host (a key in its query,
	// a user and password) is the admin's own secret: a transport's error
	// quotes the address.
	var inURL []string
	if u, err := url.Parse(srv.URL); err == nil {
		inURL = append(inURL, u.RawQuery)
		if u.User != nil {
			pw, _ := u.User.Password()
			inURL = append(inURL, u.User.String(), pw)
		}
	}
	// This is for the log: the values are taken out as they are written,
	// which a server that got them can get around (another case, another
	// encoding), so nothing the server chose goes into the detail.
	scrub := func(s string) string {
		s = mcplogin.Redact(s, secretsNow())
		for _, part := range inURL {
			s = redact(s, part)
		}
		return s
	}
	// The detail is fixed words, so nothing is taken out of it.
	fail := func(what string, err error) ([]mcpclient.Tool, []string, string) {
		slog.Warn("doctor: mcp server check failed", "server", name, "step", what, "error", clip(scrub(err.Error())))
		var le *mcplogin.Error
		if errors.As(err, &le) {
			// The login failed at a request: the resolver logged why.
			return nil, secretsNow(), le.Msg
		}
		return nil, secretsNow(), what + ": " + failureKind(err)
	}

	// Nothing is sent to a host the login is not for: the resolver gives
	// it for the server's host, or refuses in fixed words.
	login, err := logins.Server(ctx, cmp.Or(p.Scope, store.ScopeOrg), name, srv)
	if err != nil {
		return nil, secretsNow(), mcplogin.Message(err)
	}
	o = login.Apply(o)

	ctx, cancel := context.WithTimeout(ctx, mcpProbeTimeout)
	defer cancel()
	cl, err := mcpclient.DialURL(ctx, srv.URL, o)
	if err != nil {
		return fail("cannot connect", err)
	}
	defer func() { _ = cl.Close() }()
	tools, err = cl.Tools(ctx)
	if err != nil {
		return fail("cannot list its tools", err)
	}
	if tools == nil {
		tools = []mcpclient.Tool{}
	}
	return tools, secretsNow(), ""
}
