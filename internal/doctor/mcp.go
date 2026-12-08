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

// checkMCPSkills warns about each skill whose front matter names a server
// whose skills list in settings/mcp leaves the skill out: the list is a
// limit, so the skill runs without that server's tools, and only its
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
	leftOut := func(repo string, snap *config.Snapshot) (pairs []pair, own map[pair]bool) {
		set, err := d.Skills.Resolve(ctx, repo, snap)
		if err != nil || set == nil {
			return nil, nil
		}
		own = map[pair]bool{}
		for _, name := range sortedKeys(set.Skills) {
			sk := set.Skills[name]
			if sk == nil {
				continue
			}
			for _, server := range snap.MCP.Refused(sk.Name, sk.MCP) {
				p := pair{server, sk.Name}
				pairs = append(pairs, p)
				own[p] = sk.Layer == skills.LayerRepo
			}
		}
		slices.SortFunc(pairs, func(a, b pair) int {
			return cmp.Or(strings.Compare(a.server, b.server), strings.Compare(a.skill, b.skill))
		})
		return pairs, own
	}
	warn := func(p pair, repo string) {
		name := "mcp " + p.server + " skill " + p.skill
		if repo != "" {
			name += " " + repo
		}
		add(name, Warn, "the skill %s names the MCP server %s in its front matter, but the server's skills list in settings/mcp does not name the skill, so it gets none of the server's tools: an admin adds %s to the server's skills, or the skill takes %s out of its mcp list",
			clip(p.skill), clip(p.server), clip(p.skill), clip(p.server))
	}
	org := d.Config.Snapshot("")
	orgPairs, _ := leftOut("", org)
	for _, p := range orgPairs {
		warn(p, "")
	}
	for _, id := range enabledRepos(d) {
		snap := d.Config.Snapshot(id)
		pairs, own := leftOut(id, snap)
		for _, p := range pairs {
			if !own[p] && slices.Contains(orgPairs, p) && reflect.DeepEqual(org.MCP.Servers[p.server], snap.MCP.Servers[p.server]) {
				continue
			}
			warn(p, id)
		}
	}
}

// CheckMCPServer checks one server. A url server is dialled from this host
// with its credential's header and its tools are listed; a listed tool
// (not "*") the server does not offer fails. A command server runs in a
// session's sandbox, so it is checked at its first use, except that an env
// credential kojo.yaml does not hold fails now, as it would at first use.
// The header's value never appears in the detail, and the server's own text
// is clipped.
func CheckMCPServer(ctx context.Context, boot *config.Boot, name string, srv config.MCPServer) (status, detail string) {
	if srv.URL == "" {
		for _, n := range sortedKeys(srv.Env) {
			if c := srv.Env[n].Credential; c != "" {
				nc, ok := lookupCredential(boot, c)
				if !ok {
					return Fail, fmt.Sprintf("env %s names the credential %s, which kojo.yaml's credentials do not hold", clip(n), clip(c))
				}
				for _, h := range srv.Env[n].Hosts {
					if !nc.AllowsHost(h) {
						return Fail, fmt.Sprintf("env %s: %v", clip(n), nc.HostsError(clip(c), clip(h)))
					}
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
	if nc, ok := lookupCredential(boot, srv.Credential); ok {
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
// text or the header's value (the raw error goes to the log, with the key
// taken out). srv must be a url server.
func ListMCPTools(ctx context.Context, boot *config.Boot, name string, srv config.MCPServer) (tools []mcpclient.Tool, failed string) {
	o := mcpclient.Options{Timeout: min(srv.TimeoutOrDefault(), mcpProbeTimeout)}
	var secret string
	if boot != nil {
		o.PrivateHosts, o.Dev = boot.MCP.PrivateHosts, boot.Dev
	}
	if srv.Credential != "" {
		nc, ok := lookupCredential(boot, srv.Credential)
		if !ok {
			return nil, fmt.Sprintf("the credential %s is not one of kojo.yaml's credentials", clip(srv.Credential))
		}
		// Nothing is sent to a host the credential is not for.
		if u, err := url.Parse(srv.URL); err == nil && u.Hostname() != "" && !nc.AllowsHost(sandbox.EgressHost(u)) {
			return nil, nc.HostsError(clip(srv.Credential), clip(sandbox.EgressHost(u))).Error()
		}
		o.Header, o.Value = nc.HeaderName(), nc.HeaderValue()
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
	scrub := func(s string) string {
		s = redact(s, o.Value)
		s = redact(s, secret)
		for _, part := range inURL {
			s = redact(s, part)
		}
		return s
	}
	// The detail is fixed words but for a redirect's host, which the
	// server chooses after it got the credential.
	fail := func(what string, err error) ([]mcpclient.Tool, string) {
		slog.Warn("doctor: mcp server check failed", "server", name, "step", what, "error", clip(scrub(err.Error())))
		return nil, what + ": " + scrub(failureKind(err))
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
