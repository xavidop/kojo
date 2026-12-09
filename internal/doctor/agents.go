package doctor

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/xavidop/kojo/internal/agents"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/mcplogin"
	"github.com/xavidop/kojo/internal/sandbox"
)

// probeTimeout bounds a provider's model list, so a hanging provider cannot
// hang doctor.
const probeTimeout = 15 * time.Second

// probesAtOnce is how many engines or MCP servers doctor asks at once.
const probesAtOnce = 8

// Unexpected is the detail of a check that panicked: fixed words, since a
// panic's own text may quote anything. The panic and its stack are in the
// log.
const Unexpected = "the check failed unexpectedly: see the server log"

// inOrder runs fn on each job, at most probesAtOnce at a time, and returns
// the results in the jobs' order: the report does not depend on which
// provider or server answered first.
func inOrder[J, R any](jobs []J, fn func(J) R) []R {
	out := make([]R, len(jobs))
	sem := make(chan struct{}, probesAtOnce)
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			out[i] = fn(j)
		}()
	}
	wg.Wait()
	return out
}

// probed is one line of the report about an entry of a day-2 object.
type probed[C any] struct {
	check, name string
	cfg         C
}

// probeEach runs check once for each distinct entry (same name, equal
// configuration) of entries, the distinct ones at the same time, and adds
// every entry's line in the order given. Each check runs in a goroutine of
// its own, where a panic would end the process whoever called doctor: it
// is logged with its stack, and the entry's line fails as Unexpected.
func probeEach[C any](entries []probed[C], check func(name string, cfg C) (status, detail string), add func(name, status, format string, a ...any)) {
	type result struct{ status, detail string }
	var distinct []probed[C]
	which := make([]int, len(entries))
	for i, e := range entries {
		j := slices.IndexFunc(distinct, func(d probed[C]) bool { return d.name == e.name && reflect.DeepEqual(d.cfg, e.cfg) })
		if j < 0 {
			j = len(distinct)
			distinct = append(distinct, e)
		}
		which[i] = j
	}
	results := inOrder(distinct, func(e probed[C]) (r result) {
		defer func() {
			if p := recover(); p != nil {
				slog.Error("doctor: a check panicked", "check", e.check, "panic", p, "stack", string(debug.Stack()))
				r = result{Fail, Unexpected}
			}
		}()
		st, det := check(e.name, e.cfg)
		return result{st, det}
	})
	for i, e := range entries {
		add(e.check, results[which[i]].status, "%s", results[which[i]].detail)
	}
}

// checkAgents checks each engine of the org's settings/agents object
// (CheckEngine), then each enabled repository's engine entries that differ
// from the org's, named "agents <engine> <repo>". An entry equal to one
// already checked is not probed again; its result is reused. The providers
// are asked at the same time (probeEach). Without a configuration to read
// it says that nothing was checked.
func checkAgents(ctx context.Context, d Deps, add func(name, status, format string, a ...any)) {
	if d.Config == nil {
		add("agents", Skip, "no configuration loaded: the engines of settings/agents were not checked")
		return
	}
	var entries []probed[config.EngineConfig]
	org := d.Config.Snapshot("").Agents.Engines
	for _, name := range sortedKeys(org) {
		entries = append(entries, probed[config.EngineConfig]{"agents " + name, name, org[name]})
	}
	for _, id := range enabledRepos(d) {
		engines := d.Config.Snapshot(id).Agents.Engines
		for _, name := range sortedKeys(engines) {
			if o, ok := org[name]; ok && reflect.DeepEqual(o, engines[name]) {
				continue
			}
			entries = append(entries, probed[config.EngineConfig]{"agents " + name + " " + id, name, engines[name]})
		}
	}
	logins := d.logins()
	probeEach(entries, func(name string, cfg config.EngineConfig) (string, string) {
		return checkEngine(ctx, d.Boot, logins, name, cfg)
	}, add)
}

// enabledRepos are the enabled repositories, sorted.
func enabledRepos(d Deps) []string {
	var out []string
	for id, r := range d.Config.Snapshot("").Repos.Repos {
		if r.Enabled {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// CheckEngine checks one engine and returns the worst status found with
// what it found, joined by "; ":
//   - the credential is one of kojo.yaml's credentials, of a type an
//     engine takes (internal/mcplogin), and its hosts, when kojo.yaml lists
//     some, cover the engine's API host;
//   - base_url is https outside dev mode;
//   - the provider's model list answers 200 to the key, sent from this host
//     in the header and format the engine's CLI sends it in. The request
//     goes through the address guard kojo-proxy and the MCP client use: an
//     address that is not public is refused unless sandbox.proxy names the
//     host (private_hosts) or opens them all (allow_private), and nothing
//     is sent when the host or the scheme is refused;
//   - each plugin's ref is a full 40-character commit SHA;
//   - warnings: web is on; a rate of the price that is 0; agy has
//     no version; codex has no timeout.
//
// No key value appears in the detail, and the provider's answer is never
// shown: only its status. The credential is resolved by the resolver of
// boot; Run's check uses Deps.Logins.
func CheckEngine(ctx context.Context, boot *config.Boot, name string, cfg config.EngineConfig) (status, detail string) {
	return checkEngine(ctx, boot, bootLogins(boot, nil), name, cfg)
}

// CheckEngineWith is CheckEngine with the credential resolved by logins,
// the running server's one resolver (the dashboard's Agents page uses
// it); nil is the resolver of boot.
func CheckEngineWith(ctx context.Context, boot *config.Boot, logins *mcplogin.Resolver, name string, cfg config.EngineConfig) (status, detail string) {
	if logins == nil {
		logins = bootLogins(boot, nil)
	}
	return checkEngine(ctx, boot, logins, name, cfg)
}

// checkEngine is CheckEngine with the credential resolved by logins.
func checkEngine(ctx context.Context, boot *config.Boot, logins *mcplogin.Resolver, name string, cfg config.EngineConfig) (status, detail string) {
	status = OK
	var notes []string
	note := func(s, text string) {
		notes = append(notes, text)
		if s == Fail || (s == Warn && status == OK) {
			status = s
		}
	}
	ad, ok := agents.Get(name)
	if !ok {
		return Fail, fmt.Sprintf("%s is not a coding-agent engine this build knows", clip(name))
	}

	var secret string
	switch nc, err := logins.Credential(sandbox.UseEngine, cfg.Credential); {
	case cfg.Credential == "":
		note(Fail, "no credential is named")
	case mcplogin.KindOf(err) == mcplogin.NotFound:
		note(Fail, fmt.Sprintf("the credential %s is not one of kojo.yaml's credentials", clip(cfg.Credential)))
	case err != nil:
		// The credential's type is not an engine's.
		note(Fail, clip(err.Error()))
	default:
		secret = nc.Value
		key := ad.Key(cfg.BaseURL)
		if err := cfg.CheckBaseURL(boot != nil && boot.Dev); err != nil {
			// Nothing is sent: the key would travel in clear. The error is
			// fixed words, with nothing of base_url in them.
			note(Fail, err.Error())
		} else if _, err := logins.Credential(sandbox.UseEngine, cfg.Credential, key.Host); err != nil {
			// Nothing is sent to a host the credential is not for. The
			// refusal names the host, which base_url gives at any length.
			note(Fail, clip(err.Error()))
		} else {
			s, text := probeModels(ctx, boot, name, cfg.BaseURL, key, secret)
			note(s, text)
		}
	}

	for _, p := range cfg.Plugins {
		if !isFullSHA(p.Ref) {
			note(Fail, fmt.Sprintf("plugin %s: ref is not a full 40-character commit SHA", clip(p.Name)))
		}
	}
	if cfg.Web {
		note(Warn, "web is on: the CLI may use the provider's own web search and fetch tools, which run on the provider's servers outside the egress allowlist")
	}
	if p := cfg.Price; p != nil {
		// A rate of 0 is allowed, and what it prices is then counted by
		// nothing: the same warning as for a model tier without a price.
		for _, r := range []struct {
			key, tokens string
			rate        float64
		}{
			{"input_per_mtok", "input tokens", p.InputPerMTok},
			{"output_per_mtok", "output tokens", p.OutputPerMTok},
			{"cached_input_per_mtok", "input tokens the provider reads from its cache", p.CachedInputPerMTok},
		} {
			if r.rate == 0 {
				note(Warn, fmt.Sprintf("the price's %s is 0, so %s cost $0 and no budget or limit counts them", r.key, r.tokens))
			}
		}
	}
	if name == "agy" && cfg.Version == "" {
		note(Warn, "agy has no version: its installer cannot pin an older build, so the newest one the updater serves is installed")
	}
	if name == "codex" && cfg.Timeout == 0 {
		note(Warn, fmt.Sprintf("codex has no timeout (a run is bounded by the default %s): Codex reports usage only when a run ends, so spend limits stop a Codex run only after it; set a timeout to bound one", config.DefaultEngineTimeout))
	}
	if secret != "" {
		// A message never holds the key, whatever produced it.
		return status, redact(strings.Join(notes, "; "), secret)
	}
	return status, strings.Join(notes, "; ")
}

func isFullSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// probeModels asks the provider's model list with the key. The key goes in
// the adapter's header and format, as the CLI sends it (the named
// credential's own header is for kits and MCP servers). Redirects are not
// followed, so the key reaches the host that was configured and no other,
// and every connection goes through the address guard
// (mcpclient.GuardedTransport) with the proxy's private hosts, since the
// CLI reaches the same address through kojo-proxy: a base_url cannot point
// the key at the kōjō host's own network.
func probeModels(ctx context.Context, boot *config.Boot, engine, baseURL string, key agents.Key, secret string) (string, string) {
	origin := "https://" + key.Host
	if baseURL != "" {
		u, err := url.Parse(baseURL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return Fail, "base_url is not an http(s) address"
		}
		origin = u.Scheme + "://" + u.Host
	}
	path := "/v1/models"
	if engine == "agy" {
		path = "/v1beta/models"
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+path, nil)
	if err != nil {
		return Fail, "the model list request could not be built"
	}
	req.Header.Set(key.Header, fmt.Sprintf(key.Format, secret))
	// Dev mode is not passed on: it lets plain http through (checked by
	// the caller), and kojo-proxy opens no private address for it. Only
	// allow_private and private_hosts do, here as there.
	var guard mcpclient.Options
	if boot != nil {
		guard.AllowPrivate, guard.PrivateHosts = boot.Sandbox.Proxy.AllowPrivate, boot.Sandbox.Proxy.PrivateHosts
	}
	transport := mcpclient.GuardedTransport(guard)
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		Timeout:       probeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		// The key is taken out before the cut, which could leave a part
		// of it that no scrub finds.
		slog.Warn("doctor: model list request failed", "engine", engine, "error", clip(redact(unwrap(err), secret)))
		return Fail, "the model list " + clip(redact(origin+path, secret)) + " is unreachable: " + failureKind(err)
	}
	defer func() { _ = resp.Body.Close() }()
	// The body may echo the key; it is read away and never shown.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusOK:
		return OK, "the key is accepted by " + clip(origin+path)
	case http.StatusUnauthorized, http.StatusForbidden:
		return Fail, fmt.Sprintf("the key was refused by %s (HTTP %d)", clip(origin+path), resp.StatusCode)
	default:
		return Fail, fmt.Sprintf("%s answered HTTP %d, not 200", clip(origin+path), resp.StatusCode)
	}
}

// unwrap is the text of a transport error without the URL it wraps.
func unwrap(err error) string {
	if ue, ok := err.(*url.Error); ok {
		return ue.Err.Error()
	}
	return err.Error()
}

// clip is outside text made fit for a message: no control characters, one
// line, 200 characters at most.
func clip(s string) string { return clipTo(s, 200) }

// clipTo is clip with n characters at most: control and format characters
// become spaces, and a longer text is cut and ends in "...".
func clipTo(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "..."
	}
	return s
}

// redact removes secret from s.
func redact(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[redacted]")
}

// failureKind names a failed call in fixed words, chosen from the kind of
// failure. Nothing of the error's own text is in it: not a redirect's
// host either, which the server chooses once it has the credential and
// can write the credential into in a form no scrub would find. An HTTP
// status is the one the server answered with (mcpclient.StatusError),
// never digits found in the text, which holds addresses and ports.
func failureKind(err error) string {
	var redirect *mcpclient.RedirectError
	var authErr *mcpclient.AuthError
	var status *mcpclient.StatusError
	var cert *tls.CertificateVerificationError
	var tlsErr tls.RecordHeaderError
	var netErr net.Error
	var opErr *net.OpError
	msg := err.Error()
	switch {
	case errors.As(err, &redirect):
		return "redirected to another host: configure the server at its final address"
	case errors.As(err, &authErr):
		// Fixed words: the cause, a token endpoint's or a cloud SDK's, is
		// for the log.
		return authErr.Error()
	case errors.Is(err, mcpclient.ErrBlockedAddress):
		return "refused: the host resolves to an address that is not public (a private host is named in kojo.yaml's private_hosts; link-local and metadata addresses are always refused)"
	case errors.As(err, &status) && (status.Code == http.StatusUnauthorized || status.Code == http.StatusForbidden):
		return fmt.Sprintf("the credential was refused (HTTP %d)", status.Code)
	case errors.As(err, &status):
		return fmt.Sprintf("answered HTTP %d", status.Code)
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		return "timed out"
	case errors.As(err, &cert) || errors.As(err, &tlsErr) || strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:"):
		return "TLS failure"
	case errors.As(err, &opErr):
		return "the connection was refused or could not be made"
	}
	return "protocol error"
}

// checkCredentialHosts warns for each of kojo.yaml's credentials that an
// engine, a plugin or an MCP server names and that lists no hosts: whoever
// may write settings/agents or settings/mcp then decides where its value is
// sent. The warning names what uses the credential and that object.
func checkCredentialHosts(d Deps, add func(name, status, format string, a ...any)) {
	if d.Config == nil || d.Boot == nil {
		return
	}
	const engine, plugin, server = 1, 2, 4
	used := map[string]int{}
	for _, id := range append([]string{""}, enabledRepos(d)...) {
		snap := d.Config.Snapshot(id)
		for _, e := range snap.Agents.Engines {
			used[e.Credential] |= engine
			for _, p := range e.Plugins {
				used[p.Credential] |= plugin
			}
		}
		for _, srv := range snap.MCP.Servers {
			used[srv.Credential] |= server
			for _, v := range srv.Env {
				used[v.Credential] |= server
			}
		}
	}
	logins := d.logins()
	for _, name := range sortedKeys(used) {
		// Only a header credential may list no hosts (the loader refuses
		// the others without), and every use takes one, so the use asked
		// for here changes nothing.
		nc, err := logins.Credential(sandbox.UseURLServer, name)
		if err != nil || len(nc.Hosts) > 0 {
			continue
		}
		by := used[name]
		var users, objects []string
		if by&engine != 0 {
			users = append(users, "an engine")
		}
		if by&plugin != 0 {
			users = append(users, "a plugin")
		}
		if by&(engine|plugin) != 0 {
			objects = append(objects, "settings/agents")
		}
		if by&server != 0 {
			users, objects = append(users, "an MCP server"), append(objects, "settings/mcp")
		}
		verb := "uses"
		if len(users) > 1 {
			verb = "use"
		}
		add("credential "+name, Warn, "%s %s it and kojo.yaml lists no hosts for it (credentials.%s.hosts): whoever may write %s decides which host its value is sent to",
			listOf(users), verb, name, strings.Join(objects, " or "))
	}
}

// listOf is "a", "a and b" or "a, b and c".
func listOf(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}
