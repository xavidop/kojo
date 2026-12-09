package doctor

import (
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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
// the org's, named "mcp <server> <repo>", and the repository's own entries
// that sign in with OAuth even when they equal the org's: such an entry
// signs in with the repository's login, not the org's. A server equal to
// one already checked with the same login is not dialled again; its result
// is reused. The servers are dialled at the same time (probeEach). Without
// a configuration to read it says that nothing was checked.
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
			srv, scope := mcp.Servers[name], mcp.LoginScope(name, id)
			ownLogin := srv.LoginKind() == "oauth" && scope != store.ScopeOrg
			if o, ok := org[name]; ok && reflect.DeepEqual(o, srv) && !ownLogin {
				continue
			}
			entries = append(entries, probed[entry]{"mcp " + name + " " + id, name, entry{srv, scope}})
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

// checkMCPLogins warns for each stored login that no entry signs in with
// any more, one line each named "mcp login <scope>/<server>", with the
// resolver's reason (mcplogin.Resolver.Leftovers, which compares the rows
// with each scope's own settings/mcp; doctor compares nothing itself), and
// once, as "mcp logins", for the logins sealed under a previous key, which
// a server's start seals again and which no longer open once that key
// leaves secrets.previous_keys. It reads the rows only: no seal is opened
// and nothing is sent. Without a configuration it says nothing: checkMCP
// said that nothing was checked.
func checkMCPLogins(ctx context.Context, d Deps, add func(name, status, format string, a ...any)) {
	if d.Config == nil {
		return
	}
	logins := d.logins()
	left, err := logins.Leftovers(ctx, "", func(scope string) (map[string]config.MCPServer, bool) {
		return d.Config.OwnMCPServers(scope)
	})
	if err != nil {
		add("mcp logins", Fail, "%s", said(err))
		return
	}
	for _, l := range left {
		add("mcp login "+clip(l.Scope)+"/"+clip(l.Server), Warn,
			"a login without a server (%s): remove it in Settings › MCP or with kojo mcp logout", l.Reason)
	}
	switch n, err := logins.UnderPreviousKeys(ctx); {
	case err != nil:
		add("mcp logins", Fail, "%s", said(err))
	case n == 1:
		add("mcp logins", Warn, "1 login is sealed under a previous key: restart a kōjō server to seal it again before that key is removed from secrets.previous_keys (one still counted after a restart does not open under that key: connect it again or disconnect it)")
	case n > 1:
		add("mcp logins", Warn, "%d logins are sealed under a previous key: restart a kōjō server to seal them again before that key is removed from secrets.previous_keys (one still counted after a restart does not open under that key: connect it again or disconnect it)", n)
	}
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

// checkMCPLoginSkills warns about each server that signs in with an
// admin's OAuth login (LoginKind oauth) and has no skills list, or "*" in
// it: every skill whose front matter names it (with "*", every skill), a
// repository's .factory skill included, acts as that account. One line for
// each of the org's, "mcp <server> skills", then one for each enabled
// repository's entry that differs from the org's, "mcp <server> skills
// <repo>". Never a failure: a server open to every skill is allowed.
func checkMCPLoginSkills(d Deps, add func(name, status, format string, a ...any)) {
	if d.Config == nil {
		return
	}
	warn := func(name, server string, srv config.MCPServer) {
		if srv.LoginKind() != "oauth" {
			return
		}
		var how, who string
		switch {
		case len(srv.Skills) == 0:
			how, who = "has no skills list in settings/mcp", "every skill whose front matter names it"
		case slices.Contains(srv.Skills, "*"):
			how, who = `has "*" in its skills list in settings/mcp`, "every skill"
		default:
			return
		}
		add(name, Warn, "the MCP server %s signs in with an admin's OAuth login and %s, so %s acts as that account, a skill from a repository's .factory included: an admin gives the server a skills list that names the skills that need it",
			server, how, who)
	}
	org := d.Config.Snapshot("").MCP.Servers
	for _, name := range sortedKeys(org) {
		warn("mcp "+name+" skills", name, org[name])
	}
	for _, id := range enabledRepos(d) {
		servers := d.Config.Snapshot(id).MCP.Servers
		for _, name := range sortedKeys(servers) {
			if o, ok := org[name]; ok && reflect.DeepEqual(o, servers[name]) {
				continue
			}
			warn("mcp "+name+" skills "+id, name, servers[name])
		}
	}
}

// certWarning is how long before its certificate expires a server whose
// entry names a client_cert is a warning.
const certWarning = 14 * 24 * time.Hour

// CheckMCPServer checks one server. A command server runs in a session's
// sandbox, so it is checked at its first use, except that an env
// credential kojo.yaml does not hold, whose type is not for a command
// server's env, or that is not for the variable's hosts fails now, as it
// would at first use.
//
// A url server is checked in this order, the first that applies deciding
// the line:
//
//   - the names the entry gives (credential, client_cert, the oauth block's
//     client) are kojo.yaml's, of a type the field takes, for the server's
//     host (mcplogin.Resolver.Check), and the client certificate loads
//     and has not expired, all before anything is read or sent;
//   - for an OAuth sign-in: secrets.key is set, server.public_url can take
//     a sign-in back, the store can be read (Skip without one), and the
//     stored login has not lost its grant (mcplogin.Resolver.State);
//   - the server is dialled from this host with its login, as a session
//     dials it (mcplogin.Resolver.Server), which says in its own fixed
//     words that the login is sealed under a key kojo.yaml does not list,
//     that the server is not connected, or that a cloud identity did not
//     resolve, and its tools are listed: a 401 or 403 on an OAuth login is
//     the sign-in refused, and a listed tool (not "*") the server does not
//     offer fails;
//   - a client certificate that expires within certWarning is a warning;
//   - otherwise the line is ok and names the login's kind, and for OAuth
//     the account the sign-in was made as, when the provider gave one.
//
// Dates are UTC. No secret of the login and nothing the server or a
// provider said appears in the detail, but for an OAuth error code in the
// resolver's words; the server's own names, and the resolver's words with
// the names and hosts they hold, are cleaned and bounded (clip, said).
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
					return Fail, clipTo(fmt.Sprintf("env %s: %s", n, mcplogin.Message(err)), maxSaid)
				}
			}
		}
		return OK, "a command server runs in the session's sandbox: checked at first use"
	}

	p.Logins = logins
	if err := logins.Check(name, srv); err != nil {
		return Fail, said(err)
	}
	now := time.Now()
	var leaf *x509.Certificate
	certFile := clip(certFileOf(p.Boot, srv.ClientCert))
	if srv.ClientCert != "" {
		var err error
		if leaf, err = logins.Certificate(srv.ClientCert); err != nil {
			return Fail, said(err)
		}
		if !now.Before(leaf.NotAfter) {
			return Fail, fmt.Sprintf("certificate %s expired on %s", certFile, day(leaf.NotAfter))
		}
	}
	var account string
	if srv.LoginKind() == "oauth" {
		st, decided, text := oauthLogin(ctx, logins, cmp.Or(p.Scope, store.ScopeOrg), name, srv, now)
		if decided {
			return st, text
		}
		account = text
	}

	tools, login, secrets, failed := listMCPTools(ctx, p, name, srv)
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
			missing = append(missing, clip(mcplogin.Redact(want, secrets)))
		}
	}
	if len(missing) > 0 {
		return Fail, fmt.Sprintf("the server does not offer %s (it offers %d tools)", strings.Join(missing, ", "), len(have))
	}
	if leaf != nil && leaf.NotAfter.Sub(now) <= certWarning {
		return Warn, fmt.Sprintf("certificate %s expires on %s", certFile, day(leaf.NotAfter))
	}
	detail = fmt.Sprintf("connected, %d tools offered, login: %s", len(have), login.Kind)
	if login.Kind == "oauth" && account != "" {
		detail += ", signed in as " + clip(account)
	}
	return OK, detail
}

// oauthLogin decides the line of a server that signs in with OAuth before
// it is dialled, or gives the account its stored login was made as:
// without secrets.key nothing a sign-in gives can be kept; without an
// address a sign-in can come back to there is none; without a store the
// login cannot be read (Skip: nothing is known of it); a login that lost
// its grant has expired. A login sealed under a key kojo.yaml does not
// list, and a server with no login it can use, are left to the dial,
// whose resolver says so in its own fixed words with nothing sent. It
// reads the row only (mcplogin.Resolver.State).
func oauthLogin(ctx context.Context, logins *mcplogin.Resolver, scope, name string, srv config.MCPServer, now time.Time) (status string, decided bool, text string) {
	switch {
	case !logins.HasKey():
		return Fail, true, "no secrets key: set secrets.key in kojo.yaml"
	case !logins.CallbackReady():
		return Fail, true, "sign-in needs an https server.public_url"
	case !logins.HasStore():
		return Skip, true, "the logins could not be read"
	}
	st, err := logins.State(ctx, scope, name, srv)
	switch {
	case err != nil:
		return Fail, true, said(err)
	case st.Status == mcplogin.StateNeedsLogin && !st.Expiry.IsZero() && !st.Expiry.After(now):
		return Fail, true, fmt.Sprintf("sign-in expired on %s: connect again in Settings › MCP", day(st.Expiry))
	case st.Status == mcplogin.StateNeedsLogin:
		// The provider gave no expiry, or the grant was lost before it.
		return Fail, true, "sign-in expired: connect again in Settings › MCP"
	}
	return "", false, st.Account
}

// certFileOf is the cert_file of kojo.yaml's credential name, as the
// configuration writes it; the credential's name when boot does not hold
// it (a resolver built without boot).
func certFileOf(boot *config.Boot, name string) string {
	if boot != nil {
		if nc, ok := boot.Credentials[name]; ok && nc.CertFile != "" {
			return nc.CertFile
		}
	}
	return name
}

// maxSaid bounds the resolver's words in a detail. Its fixed words run to
// about 230 characters, so clip's 200 would cut the remedy off ordinary
// messages; 512 leaves room for them and for names of a usual length.
const maxSaid = 512

// said is the resolver's words for err (mcplogin.Message) as a detail:
// one line with no control or format character, at most maxSaid
// characters (clipTo). They are fixed words and names, but a name can be
// as long as kojo.yaml or an authorization server made it, and hold
// anything its writer put there: a cert_file, a server's host, a token
// endpoint's host.
func said(err error) string { return clipTo(mcplogin.Message(err), maxSaid) }

// day is t's date in UTC, as doctor writes dates.
func day(t time.Time) string { return t.UTC().Format("2 Jan 2006") }

// ListMCPTools dials a url server from this host with its login, as a
// session dials it (mcplogin.Resolver.Server), and lists its tools. When
// it cannot, tools is nil and failed says why in fixed words: what kind of
// failure it was, never the server's own text, a secret of the login or
// the host of a redirect (the raw error goes to the log, with the login's
// secrets taken out); a login that does not resolve, or whose cloud
// identity does not, is said in the resolver's words, cleaned and bounded
// (said); a 401 or 403 on an OAuth login (authorization_code or
// client_credentials) is "the sign-in was refused (HTTP <code>)". The
// tools are scrubbed of the login's secrets (scrubTools). srv must be a url
// server.
func ListMCPTools(ctx context.Context, p MCPProbe, name string, srv config.MCPServer) (tools []mcpclient.Tool, failed string) {
	tools, _, _, failed = listMCPTools(ctx, p, name, srv)
	return tools, failed
}

// listMCPTools is ListMCPTools that also gives the login it resolved (nil
// when it resolved none) and the login's secrets as they were at the end,
// for the caller's own text about the server.
func listMCPTools(ctx context.Context, p MCPProbe, name string, srv config.MCPServer) (tools []mcpclient.Tool, login *mcplogin.Login, secrets []string, failed string) {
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
	// This is for the log: the values are taken out as they are written
	// and query-escaped, longest first (so a credential inside the
	// address's query does not leave the rest of the query), which a
	// server that got them can get around (another case, another
	// encoding), so nothing the server chose goes into the detail.
	scrub := func(s string) string {
		return mcplogin.Redact(s, append(secretsNow(), inURL...))
	}
	// The detail is fixed words, or the resolver's (mcplogin.Error), so
	// nothing is taken out of it.
	fail := func(what string, err error) ([]mcpclient.Tool, *mcplogin.Login, []string, string) {
		attrs := []any{"server", name, "step", what, "error", clip(scrub(err.Error()))}
		// The redirect's host is not in the error's text; it is here.
		if redirect := (*mcpclient.RedirectError)(nil); errors.As(err, &redirect) {
			attrs = append(attrs, "redirected_to", clip(scrub(redirect.Host)))
		}
		slog.Warn("doctor: mcp server check failed", attrs...)
		var le *mcplogin.Error
		var status *mcpclient.StatusError
		switch {
		case errors.As(err, &le):
			// The login failed at a request: the resolver logged why. Its
			// words are not fixed: they may name a host a server or an
			// authorization server chose, and an OAuth error code
			// (mcplogin.Error), which doctor shows to an operator as they
			// are, cleaned and bounded.
			return nil, login, secretsNow(), clipTo(le.Msg, maxSaid)
		case signsIn(login) && errors.As(err, &status) && (status.Code == http.StatusUnauthorized || status.Code == http.StatusForbidden):
			// The token was sent and not taken (after a 401, the resolver
			// renews it once and the request is sent again).
			return nil, login, secretsNow(), fmt.Sprintf("the sign-in was refused (HTTP %d)", status.Code)
		}
		return nil, login, secretsNow(), what + ": " + failureKind(err)
	}

	// Nothing is sent to a host the login is not for: the resolver gives
	// it for the server's host, or refuses in fixed words.
	var err error
	login, err = logins.Server(ctx, cmp.Or(p.Scope, store.ScopeOrg), name, srv)
	if err != nil {
		return nil, nil, secretsNow(), said(err)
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
	return scrubTools(tools, secretsNow()), login, secretsNow(), ""
}

// scrubTools is a server's listing as kōjō shows it: a server may write
// what it was sent into its tools, so a tool whose name holds one of
// secrets is left out and each description is scrubbed of them
// (mcplogin.Redact). The input schemas are not kept: no caller shows them.
func scrubTools(tools []mcpclient.Tool, secrets []string) []mcpclient.Tool {
	out := make([]mcpclient.Tool, 0, len(tools))
	for _, t := range tools {
		if mcplogin.Redact(t.Name, secrets) != t.Name {
			continue
		}
		t.Description, t.InputSchema = mcplogin.Redact(t.Description, secrets), nil
		out = append(out, t)
	}
	return out
}

// signsIn reports whether login is an OAuth sign-in, whose token a 401 or
// 403 refused: authorization_code or client_credentials.
func signsIn(login *mcplogin.Login) bool {
	return login != nil && (login.Kind == "oauth" || login.Kind == "client_credentials")
}
