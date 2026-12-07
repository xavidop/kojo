package doctor

import (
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
)

// mcpProbeTimeout bounds the dial and the tool listing of one server, so a
// hanging server cannot hang doctor.
const mcpProbeTimeout = 20 * time.Second

// checkMCP checks each server of the org's settings/mcp object
// (CheckMCPServer), then each enabled repository's servers that differ from
// the org's, named "mcp <server> <repo>". A server equal to one already
// checked is not dialled again; its result is reused.
func checkMCP(ctx context.Context, d Deps, add func(name, status, format string, a ...any)) {
	if d.Config == nil {
		return
	}
	type result struct{ status, detail string }
	type done struct {
		name string
		srv  config.MCPServer
		result
	}
	var seen []done
	run := func(name string, srv config.MCPServer) result {
		for _, s := range seen {
			if s.name == name && reflect.DeepEqual(s.srv, srv) {
				return s.result
			}
		}
		st, det := CheckMCPServer(ctx, d.Boot, name, srv)
		seen = append(seen, done{name, srv, result{st, det}})
		return result{st, det}
	}
	org := d.Config.Snapshot("").MCP.Servers
	for _, name := range sortedKeys(org) {
		r := run(name, org[name])
		add("mcp "+name, r.status, "%s", r.detail)
	}
	for _, id := range enabledRepos(d) {
		servers := d.Config.Snapshot(id).MCP.Servers
		for _, name := range sortedKeys(servers) {
			if o, ok := org[name]; ok && reflect.DeepEqual(o, servers[name]) {
				continue
			}
			r := run(name, servers[name])
			add("mcp "+name+" "+id, r.status, "%s", r.detail)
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
	// The header value holds the secret; so does anything built from it.
	scrub := func(s string) string {
		s = redact(s, o.Value)
		return redact(clip(s), secret)
	}
	fail := func(what string, err error) ([]mcpclient.Tool, string) {
		slog.Warn("doctor: mcp server check failed", "server", name, "step", what, "error", scrub(err.Error()))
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
