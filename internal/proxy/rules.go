package proxy

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/netguard"
	"github.com/xavidop/kojo/internal/sandbox"
)

// sandboxIDPattern keeps a sandbox ID usable as a proxy username, a URL path
// segment and a URL userinfo without escaping.
var sandboxIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// headerNamePattern is the token syntax of an HTTP header name.
var headerNamePattern = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")

// rules is a Policy checked and normalized once, when it is set.
type rules struct {
	sandboxID string
	token     string
	allow     []entry
	creds     []credential
	// setAt is when the client set the policy, by the client's clock: the
	// set_at of an admin API Set, or the time a Restore carries. A Restore
	// only replaces a policy set earlier. It is zero for a policy set without
	// one (Server.Set), which no Restore replaces.
	setAt time.Time
}

// compile validates a policy. A malformed policy is refused as a whole: a
// half-applied allowlist would be worse than the previous one.
func compile(p Policy) (*rules, error) {
	if !sandboxIDPattern.MatchString(p.SandboxID) {
		return nil, fmt.Errorf("proxy: invalid sandbox ID %q: use letters, digits, '.', '_' and '-'", p.SandboxID)
	}
	if p.Token == "" {
		return nil, errors.New("proxy: policy needs a token")
	}
	r := &rules{sandboxID: p.SandboxID, token: p.Token}
	for _, s := range p.EgressAllow {
		e, err := parseEntry(s)
		if err != nil {
			return nil, fmt.Errorf("proxy: egress_allow: %w", err)
		}
		r.allow = append(r.allow, e)
	}
	for _, c := range p.Credentials {
		at, err := parseEntry(c.Host)
		if err != nil {
			return nil, fmt.Errorf("proxy: credential %q: %w", c.Name, err)
		}
		c.Host = at.String()
		if c.Header == "" {
			c.Header = "Authorization"
		}
		if !headerNamePattern.MatchString(c.Header) {
			return nil, fmt.Errorf("proxy: credential %q: invalid header name", c.Name)
		}
		if c.Value == "" {
			return nil, fmt.Errorf("proxy: credential %q: empty value", c.Name)
		}
		if strings.ContainsAny(c.Value, "\r\n\x00") {
			return nil, fmt.Errorf("proxy: credential %q: value holds a control character", c.Name)
		}
		r.creds = append(r.creds, credential{HostCredential: c, at: at})
	}
	return r, nil
}

// entry is a host of an allowlist or a credential, normalized: a host or
// "*.suffix" pattern and the port it is for. An entry without a port is
// for the default ports, 443 and 80; any other port has to be named.
type entry struct {
	host string
	port string
}

// credential is a credential with the entry its Host was parsed into.
type credential struct {
	sandbox.HostCredential
	at entry
}

// parseEntry parses a host or "*.suffix" pattern with an optional ":port".
// A to Z are lower-cased and nothing else changes (netguard.LowerASCII): an
// entry written outside ASCII keeps its bytes, and no request's host
// matches it (netguard.MatchHost).
func parseEntry(s string) (entry, error) {
	h := netguard.LowerASCII(strings.TrimSpace(s))
	var port string
	if host, p, err := net.SplitHostPort(h); err == nil {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != p {
			return entry{}, fmt.Errorf("%q: a port is a number from 1 to 65535", s)
		}
		h, port = host, p
	}
	pat, err := normalizePattern(h)
	if err != nil {
		return entry{}, err
	}
	return entry{host: pat, port: port}, nil
}

// String is the entry as an allowlist names it.
func (e entry) String() string {
	if e.port == "" {
		return e.host
	}
	return net.JoinHostPort(e.host, e.port)
}

// matches reports whether a request to host (normalized) on port is one
// the entry is for.
func (e entry) matches(host, port string) bool {
	if !matchHost(e.host, host) {
		return false
	}
	if e.port == "" {
		return port == "443" || port == "80"
	}
	return port == e.port
}

// normalizePattern lower-cases the letters A to Z of a host or "*.suffix"
// pattern (netguard.LowerASCII) and drops a port (private hosts are names,
// not ports; an allowlist keeps its ports through parseEntry). Anything
// else (a URL, a path, a wildcard elsewhere) is an error.
func normalizePattern(entry string) (string, error) {
	h := netguard.LowerASCII(strings.TrimSpace(entry))
	if strings.ContainsAny(h, "/@?# \t") {
		return "", fmt.Errorf("%q is not a hostname", entry)
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	h = strings.TrimSuffix(strings.Trim(h, "[]"), ".")
	if h == "" {
		return "", errors.New("empty host")
	}
	rest := strings.TrimPrefix(h, "*.")
	if rest == "" || strings.Contains(rest, "*") {
		return "", fmt.Errorf("%q: a wildcard must be a leading \"*.\"", entry)
	}
	return h, nil
}

// normalizeHost prepares a request's host for matching: A to Z lower-cased
// and nothing else changed.
func normalizeHost(host string) string { return netguard.NormalizeHost(host) }

// matchHost reports whether host (normalized) matches pattern: the same
// name, or any subdomain of example.com for "*.example.com". A host that
// holds a byte outside ASCII or a '%' matches nothing, so a sandbox that
// names one in a CONNECT or an absolute URL is denied (denied_host) and
// nothing is resolved: net/http's transport would dial what IDNA makes of
// it, another name than the one matched.
func matchHost(pattern, host string) bool { return netguard.MatchHost(pattern, host) }

// allows reports whether the sandbox may reach host on port. An empty
// allowlist denies everything.
func (r *rules) allows(host, port string) bool {
	for _, e := range r.allow {
		if e.matches(host, port) {
			return true
		}
	}
	return false
}

// credentialsFor returns the credentials set on requests to host on port,
// without the ones that have expired. A credential is set only on the
// ports its own host entry names, the default ones when it names none.
func (r *rules) credentialsFor(host, port string, now time.Time) []sandbox.HostCredential {
	var out []sandbox.HostCredential
	for _, c := range r.creds {
		if !c.at.matches(host, port) {
			continue
		}
		if !c.Expires.IsZero() && !now.Before(c.Expires) {
			continue
		}
		out = append(out, c.HostCredential)
	}
	return out
}

// intercepts reports whether TLS to host on port must be terminated: it
// has a credential there, expired or not. An expired credential keeps the
// host intercepted so a refreshed one applies without a new connection.
func (r *rules) intercepts(host, port string) bool {
	for _, c := range r.creds {
		if c.at.matches(host, port) {
			return true
		}
	}
	return false
}

// inject sets the credential on a request's headers and reports whether it
// did. The header is set when the request has none, and replaced when it
// carries the placeholder, either as is or inside a Basic value. A header
// the sandbox filled with something else is left alone.
func inject(h headerSetter, c sandbox.HostCredential) bool {
	values := h.Values(c.Header)
	if len(values) == 0 {
		h.Set(c.Header, c.Value)
		return true
	}
	if c.Placeholder == "" {
		return false
	}
	for _, v := range values {
		if strings.Contains(v, c.Placeholder) || basicCarries(v, c.Placeholder) {
			h.Set(c.Header, c.Value)
			return true
		}
	}
	return false
}

// readOnlyRequest reports whether a read-only credential may be set on a
// request.
//
// On a host that serves git (gitFetch) that is git's fetch and nothing else:
// its ref discovery, GET .../info/refs?service=git-upload-pack (see
// gitRefsPath), and its POST to .../git-upload-pack (see gitFetchPath). An
// API read on that host gets no credential either: GitLab answers a
// Maintainer's GET with a project's CI/CD variables and its runners token,
// Forgejo an admin's with Actions variables and webhook secrets. A push is
// a POST to git-receive-pack, so it never gets one.
//
// On a host that serves only an API (api.github.com, api.bitbucket.org,
// which a kit has to name) it is a safe HTTP method, except a read that
// hands out a token which can write (see tokenPath): registry tokens and
// Actions runner registration tokens.
//
// A request counts as git's only when its URL, as forwarded, is exactly
// git's: no percent-escapes in the path (git does not escape it), a clean
// path (no empty, "." or ".." segment, no trailing slash), at least one
// segment before git's own, and not under a forge's API route (see
// apiRoute). That last rule keeps the writing APIs out whose path ends in a
// name the caller chooses, such as GitLab's
// /api/v4/projects/:id/repository/files/:path, Forgejo's
// /api/v1/repos/:owner/:repo/contents/:path and Bitbucket's
// /!api/2.0/repositories/:workspace/:slug, which creates a repository. The
// token paths cannot end in git's segments, so they stay out on both kinds
// of host.
func readOnlyRequest(method string, u *url.URL, gitFetch bool) bool {
	if u == nil || tokenPath(u.Path) {
		return false
	}
	if gitFetch {
		switch method {
		case "GET":
			return gitRefsPath(u)
		case "POST":
			return gitFetchPath(u)
		}
		return false
	}
	switch method {
	case "GET", "HEAD", "OPTIONS":
		return true
	}
	return false
}

// gitRefsPath reports whether u is git's ref discovery for a fetch: a clean
// path ending in /info/refs after at least one other segment, outside the
// API routes, with exactly the query git sends (see readOnlyRequest).
func gitRefsPath(u *url.URL) bool {
	return u.RawQuery == "service=git-upload-pack" && gitPath(u, "/info/refs")
}

// gitFetchPath reports whether u is the path of git's fetch (see
// readOnlyRequest).
func gitFetchPath(u *url.URL) bool {
	return gitPath(u, "/git-upload-pack")
}

// gitPath reports whether u's path is clean and unescaped, ends in suffix
// after at least one other segment, and is not under an API route.
func gitPath(u *url.URL, suffix string) bool {
	p := u.Path
	if u.RawPath != "" || !strings.HasPrefix(p, "/") || path.Clean(p) != p {
		return false
	}
	if !strings.HasSuffix(p, suffix) || len(p) == len(suffix) {
		return false
	}
	return !apiRoute(strings.Split(p, "/"))
}

// apiRoute reports whether a path's segments go through a forge's API: a
// segment "api" followed by a version (apiVersion: "v4", "1.0", "2.0"),
// "graphql", "forgejo" or "packages", or Bitbucket's "!api" alias on
// bitbucket.org; in any case. bitbucket.org serves its API under /api/2.0
// too, where POST .../repositories/:workspace/git-upload-pack creates a
// repository. A group or repository named "api" (GitLab reserves the name
// only at the top level) is not one, unless what follows it looks like
// one of these.
func apiRoute(segs []string) bool {
	for i, seg := range segs {
		if strings.EqualFold(seg, "!api") {
			return true
		}
		if !strings.EqualFold(seg, "api") || i+1 == len(segs) {
			continue
		}
		switch next := strings.ToLower(segs[i+1]); {
		case next == "graphql", next == "forgejo", next == "packages", apiVersion(next):
			return true
		}
	}
	return false
}

// apiVersion reports whether s is an API version: v?[0-9]+(\.[0-9]+)?.
func apiVersion(s string) bool {
	s = strings.TrimPrefix(s, "v")
	major, minor, dotted := strings.Cut(s, ".")
	return digits(major) && (!dotted || digits(minor))
}

// digits reports whether s is one or more ASCII digits.
func digits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// tokenPath reports whether p, cleaned and in any case, with or without an
// extension on the last segment (Rails routes /jwt/auth.json to the same
// action), is a route that answers a read with a token that can write:
//
//   - .../jwt/auth (GitLab) and .../v2/token (Forgejo, Gitea): a container
//     registry token, which can push when the request asks for that scope;
//   - .../conan/<version>/users/authenticate (GitLab, Forgejo, Gitea): a
//     Conan registry token, which uploads packages;
//   - .../runners/registration-token (Forgejo and Gitea Actions, for a
//     repository, an organization, a user or the instance): Forgejo creates
//     the token on the first read, and a runner registered with it is sent
//     the repository's jobs, each with a token that can push and with the
//     workflow's secrets. Forgejo answers it to a repository administrator,
//     which kōjō's bot is on every enabled repository.
func tokenPath(p string) bool {
	segs := strings.Split(strings.ToLower(path.Clean("/"+p)), "/")
	n := len(segs)
	if n < 3 {
		return false
	}
	prev := segs[n-2]
	last, _, _ := strings.Cut(segs[n-1], ".")
	switch {
	case prev == "jwt" && last == "auth", prev == "v2" && last == "token":
		return true
	case prev == "runners" && last == "registration-token":
		return true
	case prev == "users" && last == "authenticate":
		return n >= 5 && segs[n-4] == "conan"
	}
	return false
}

// headerSetter is the part of http.Header inject needs.
type headerSetter interface {
	Values(key string) []string
	Set(key, value string)
}

// basicCarries reports whether value is "Basic <base64>" whose decoded
// user:password holds placeholder. Git sends tokens that way.
func basicCarries(value, placeholder string) bool {
	scheme, enc, ok := strings.Cut(strings.TrimSpace(value), " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return false
	}
	enc = strings.TrimSpace(enc)
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(enc)
		if err != nil {
			return false
		}
	}
	return strings.Contains(string(raw), placeholder)
}
