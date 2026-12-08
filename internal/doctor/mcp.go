package doctor

import (
	"cmp"
	"context"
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
	var entries []probed[config.MCPServer]
	org := d.Config.Snapshot("").MCP.Servers
	for _, name := range sortedKeys(org) {
		entries = append(entries, probed[config.MCPServer]{"mcp " + name, name, org[name]})
	}
	for _, id := range enabledRepos(d) {
		servers := d.Config.Snapshot(id).MCP.Servers
		for _, name := range sortedKeys(servers) {
			if o, ok := org[name]; ok && reflect.DeepEqual(o, servers[name]) {
				continue
			}
			entries = append(entries, probed[config.MCPServer]{"mcp " + name + " " + id, name, servers[name]})
		}
	}
	probeEach(entries, func(name string, srv config.MCPServer) (string, string) {
		return CheckMCPServer(ctx, d.Boot, name, srv)
	}, add)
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
// with its credential's header and its tools are listed; a listed tool
// (not "*") the server does not offer fails. A command server runs in a
// session's sandbox, so it is checked at its first use, except that an env
// credential kojo.yaml does not hold, whose type is not for a command
// server's env, or that is not for the variable's hosts fails now, as it
// would at first use.
// The header's value never appears in the detail, and the server's own text
// is clipped.
func CheckMCPServer(ctx context.Context, boot *config.Boot, name string, srv config.MCPServer) (status, detail string) {
	logins := bootLogins(boot, nil)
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

	tools, failed := ListMCPTools(ctx, boot, name, srv)
	if failed != "" {
		return Fail, failed
	}
	have := make([]string, 0, len(tools))
	for _, t := range tools {
		have = append(have, t.Name)
	}
	var secret string
	if nc, err := logins.Credential(sandbox.UseURLServer, srv.Credential); err == nil {
		secret = nc.Value
	}
	var missing []string
	for _, want := range srv.Tools {
		if want != "*" && !slices.Contains(have, want) {
			missing = append(missing, redact(clip(want), secret))
		}
	}
	if len(missing) > 0 {
		return Fail, fmt.Sprintf("the server does not offer %s (it offers %d tools)", strings.Join(missing, ", "), len(have))
	}
	return OK, fmt.Sprintf("connected, %d tools offered", len(have))
}

// ListMCPTools dials a url server from this host with its credential's
// header and lists its tools. When it cannot, tools is nil and failed says
// why in fixed words: what kind of failure it was, never the server's own
// text, the header's value or the host of a redirect (the raw error goes
// to the log, with the key taken out). srv must be a url server.
func ListMCPTools(ctx context.Context, boot *config.Boot, name string, srv config.MCPServer) (tools []mcpclient.Tool, failed string) {
	o := mcpclient.Options{Timeout: min(srv.TimeoutOrDefault(), mcpProbeTimeout)}
	var secret string
	if boot != nil {
		o.PrivateHosts, o.Dev = boot.MCP.PrivateHosts, boot.Dev
	}
	if srv.Credential != "" {
		// Nothing is sent to a host the credential is not for, nor a
		// credential of a type that is not sent as a header: the header is
		// the one the resolver gives for the server's host.
		logins := bootLogins(boot, nil)
		ref := sandbox.CredentialRef{Name: srv.Credential, Use: sandbox.UseURLServer}
		if u, err := url.Parse(srv.URL); err == nil && u.Hostname() != "" {
			ref.Hosts = []string{sandbox.EgressHost(u)}
		}
		var hcs []sandbox.HostCredential
		nc, err := logins.Credential(ref.Use, ref.Name)
		if err == nil && len(ref.Hosts) > 0 {
			// An address with no host is refused by the dial, which then
			// sends nothing and needs no header.
			hcs, err = logins.HostCredentials(ref)
		}
		switch {
		case mcplogin.KindOf(err) == mcplogin.NotFound:
			return nil, fmt.Sprintf("the credential %s is not one of kojo.yaml's credentials", clip(srv.Credential))
		case err != nil:
			return nil, err.Error()
		}
		if len(hcs) > 0 {
			o.Header, o.Value = hcs[0].Header, hcs[0].Value
		}
		secret = nc.Value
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
	// The header value holds the secret; so does anything built from it.
	// This is for the log: the values are taken out as they are written,
	// which a server that got them can get around (another case, another
	// encoding), so nothing the server chose goes into the detail.
	scrub := func(s string) string {
		s = redact(s, o.Value)
		s = redact(s, secret)
		for _, part := range inURL {
			s = redact(s, part)
		}
		return s
	}
	// The detail is fixed words, so nothing is taken out of it.
	fail := func(what string, err error) ([]mcpclient.Tool, string) {
		slog.Warn("doctor: mcp server check failed", "server", name, "step", what, "error", clip(scrub(err.Error())))
		return nil, what + ": " + failureKind(err)
	}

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
	return tools, ""
}
