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
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/xavidop/kojo/internal/agents"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/mcpclient"
)

// probeTimeout bounds a provider's model list, so a hanging provider cannot
// hang doctor.
const probeTimeout = 15 * time.Second

// checkAgents checks each engine of the org's settings/agents object
// (CheckEngine), then each enabled repository's engine entries that differ
// from the org's, named "agents <engine> <repo>". An entry equal to one
// already checked is not probed again; its result is reused.
func checkAgents(ctx context.Context, d Deps, add func(name, status, format string, a ...any)) {
	if d.Config == nil {
		return
	}
	type result struct{ status, detail string }
	type done struct {
		engine string
		cfg    config.EngineConfig
		result
	}
	var seen []done
	run := func(name string, cfg config.EngineConfig) result {
		for _, s := range seen {
			if s.engine == name && reflect.DeepEqual(s.cfg, cfg) {
				return s.result
			}
		}
		st, det := CheckEngine(ctx, d.Boot, name, cfg)
		seen = append(seen, done{name, cfg, result{st, det}})
		return result{st, det}
	}
	org := d.Config.Snapshot("").Agents.Engines
	for _, name := range sortedKeys(org) {
		r := run(name, org[name])
		add("agents "+name, r.status, "%s", r.detail)
	}
	for _, id := range enabledRepos(d) {
		engines := d.Config.Snapshot(id).Agents.Engines
		for _, name := range sortedKeys(engines) {
			if o, ok := org[name]; ok && reflect.DeepEqual(o, engines[name]) {
				continue
			}
			r := run(name, engines[name])
			add("agents "+name+" "+id, r.status, "%s", r.detail)
		}
	}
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
//   - the credential is one of kojo.yaml's credentials;
//   - the provider's model list answers 200 to the key, sent from this host
//     in the header and format the engine's CLI sends it in;
//   - each plugin's ref is a full 40-character commit SHA;
//   - warnings: web is on; a price without a rate for cached input; agy has
//     no version; codex has no timeout.
//
// No key value appears in the detail, and the provider's answer is never
// shown: only its status.
func CheckEngine(ctx context.Context, boot *config.Boot, name string, cfg config.EngineConfig) (status, detail string) {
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
	switch nc, found := lookupCredential(boot, cfg.Credential); {
	case cfg.Credential == "":
		note(Fail, "no credential is named")
	case !found:
		note(Fail, fmt.Sprintf("the credential %s is not one of kojo.yaml's credentials", clip(cfg.Credential)))
	default:
		secret = nc.Value
		key := ad.Key(cfg.BaseURL)
		s, text := probeModels(ctx, name, cfg.BaseURL, key, secret)
		note(s, text)
	}

	for _, p := range cfg.Plugins {
		if !isFullSHA(p.Ref) {
			note(Fail, fmt.Sprintf("plugin %s: ref is not a full 40-character commit SHA", clip(p.Name)))
		}
	}
	if cfg.Web {
		note(Warn, "web is on: the CLI may use the provider's own web search and fetch tools, which run on the provider's servers outside the egress allowlist")
	}
	if p := cfg.Price; p != nil && p.CachedInputPerMTok == 0 && (p.InputPerMTok > 0 || p.OutputPerMTok > 0) {
		note(Warn, "the price has no cached_input_per_mtok, so input tokens the provider reads from its cache cost $0 and no budget or limit counts them; set it to the provider's rate for cached input")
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

func lookupCredential(boot *config.Boot, name string) (config.NamedCredential, bool) {
	if boot == nil || name == "" {
		return config.NamedCredential{}, false
	}
	nc, ok := boot.Credentials[name]
	return nc, ok && nc.Value != ""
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
// followed, so the key reaches the host that was configured and no other.
func probeModels(ctx context.Context, engine, baseURL string, key agents.Key, secret string) (string, string) {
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
	client := &http.Client{
		Timeout:       probeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		slog.Warn("doctor: model list request failed", "engine", engine, "error", redact(clip(unwrap(err)), secret))
		return Fail, "the model list " + redact(clip(origin+path), secret) + " is unreachable: " + failureKind(err)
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
func clip(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "..."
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

var statusRE = regexp.MustCompile(`\b([1-5][0-9][0-9])\b`)

// failureKind names a failed call in fixed words, chosen from the kind of
// failure. Nothing of the error's own text is in it, except the three
// digits of an HTTP status and, for a redirect, the clipped host.
func failureKind(err error) string {
	var redirect *mcpclient.RedirectError
	var cert *tls.CertificateVerificationError
	var tlsErr tls.RecordHeaderError
	var netErr net.Error
	var opErr *net.OpError
	msg := err.Error()
	switch {
	case errors.As(err, &redirect):
		return "redirected to another host (" + clip(redirect.Host) + "): configure the server at its final address"
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		return "timed out"
	case errors.As(err, &cert) || errors.As(err, &tlsErr) || strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:"):
		return "TLS failure"
	case errors.As(err, &opErr):
		return "the connection was refused or could not be made"
	}
	if m := statusRE.FindStringSubmatch(msg); m != nil {
		return "answered HTTP " + m[1]
	}
	return "protocol error"
}
