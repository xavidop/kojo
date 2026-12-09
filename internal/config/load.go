package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/netguard"
)

// Sandbox driver names.
const (
	DriverSBX    = "sbx"
	DriverK8s    = "k8s"
	DriverE2B    = "e2b"
	DriverDocker = "docker"
	DriverFake   = "fake"
)

// Merge policy modes.
const (
	MergeDraftOnly = "draft_only"
	MergeAsk       = "ask"
	MergeAuto      = "auto_merge"
)

// Roles, weakest first.
const (
	RoleViewer    = "viewer"
	RoleSkillEdit = "skill:edit"
	RoleOperator  = "operator"
	RoleAdmin     = "admin"
)

// Roles lists every role, weakest first.
var Roles = []string{RoleViewer, RoleSkillEdit, RoleOperator, RoleAdmin}

// ModelProviders lists the model providers the embedded gateway can call.
var ModelProviders = []string{"anthropic", "openai", "googleai", "vertexai", "azure", "bedrock", "openrouter", "ollama", "mock"}

// Load reads kojo.yaml, expands ${VAR} references from the environment,
// applies defaults and validates. Unknown keys are errors.
func Load(path string) (*Boot, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	b, err := Parse(raw, os.LookupEnv)
	if err != nil {
		return nil, fmt.Errorf("config: %s: %w", path, err)
	}
	return b, nil
}

// Parse is Load on bytes, with the environment passed in.
func Parse(raw []byte, env func(string) (string, bool)) (*Boot, error) {
	b, err := decode(raw, env)
	if err != nil {
		return nil, err
	}
	if err := b.Validate(); err != nil {
		return nil, err
	}
	return b, nil
}

// LoadProxy reads the kojo.yaml of a standalone kojo-proxy (`kojo proxy`).
// The proxy reads sandbox.proxy and nothing else, so that is all the file
// needs and all that is checked: the Helm chart gives the proxy pods a file
// of their own, and with it none of kōjō's credentials (the database URL,
// the session secret, forge and model keys). A whole kojo.yaml is read as
// well. As with Load, unknown keys are errors and every ${VAR} the file
// names must be set.
func LoadProxy(path string) (*Boot, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	b, err := ParseProxy(raw, os.LookupEnv)
	if err != nil {
		return nil, fmt.Errorf("config: %s: %w", path, err)
	}
	return b, nil
}

// ParseProxy is LoadProxy on bytes, with the environment passed in.
func ParseProxy(raw []byte, env func(string) (string, bool)) (*Boot, error) {
	b, err := decode(raw, env)
	if err != nil {
		return nil, err
	}
	var errs []error
	p := b.Sandbox.Proxy
	if p.AdminToken == "" {
		errs = append(errs, errors.New("sandbox.proxy.admin_token is required: kōjō drives the proxy through its admin API with it"))
	}
	errs = append(errs, p.problems()...)
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return b, nil
}

// problems are the checks of sandbox.proxy that kojo serve (Validate) and a
// standalone kojo-proxy (ParseProxy) both make: the settings the proxy itself
// runs with.
func (p ProxySettings) problems() []error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if (p.CACertFile == "") != (p.CAKeyFile == "") {
		bad("sandbox.proxy needs both ca_cert_file and ca_key_file, or neither")
	}
	if p.MaxConnsPerSandbox < 1 {
		bad("sandbox.proxy.max_conns_per_sandbox %d is less than 1", p.MaxConnsPerSandbox)
	}
	if p.IdleTimeout.D() < time.Second {
		bad("sandbox.proxy.idle_timeout %s is less than 1s", p.IdleTimeout.D())
	}
	for _, h := range p.PrivateHosts {
		if err := ValidHostPattern(h); err != nil {
			bad("sandbox.proxy.private_hosts: %v", err)
		} else if _, _, hasPort := SplitHostPattern(h); hasPort {
			// The allowlist decides the ports; this names hosts.
			bad("sandbox.proxy.private_hosts: %q: name the host without a port", h)
		}
	}
	return errs
}

// decode expands the file's ${VAR} references, decodes it, refusing unknown
// keys, and applies the defaults.
func decode(raw []byte, env func(string) (string, bool)) (*Boot, error) {
	expanded, err := Interpolate(raw, env)
	if err != nil {
		return nil, err
	}
	var b Boot
	dec := yaml.NewDecoder(bytes.NewReader(expanded))
	dec.KnownFields(true)
	if err := dec.Decode(&b); err != nil {
		return nil, err
	}
	b.ApplyDefaults()
	return &b, nil
}

var interpRE = regexp.MustCompile(`\$\$|\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// Interpolate replaces ${VAR} and ${VAR:-default} in the document's scalar
// values with values from env, and returns the resulting YAML. "$$" is a
// literal dollar. Every unset variable without a default is reported in one
// error.
//
// Substitution happens on the parsed document, not on its text: a value is
// always one YAML scalar whatever it contains (a PEM key with newlines, a
// password with "#" or ": "), keys and comments are never touched, and a
// commented-out block does not demand its variables.
func Interpolate(raw []byte, env func(string) (string, bool)) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		if bytes.Contains(raw, []byte("${")) {
			// The usual cause: "{ url: ${DATABASE_URL} }". Inside a flow
			// mapping or list the braces of a reference are YAML syntax.
			return nil, fmt.Errorf("%w (a ${VAR} reference inside { } or [ ] must be quoted: \"${VAR}\")", err)
		}
		return nil, err
	}
	if doc.Kind == 0 {
		return raw, nil // an empty document
	}
	var missing []string
	var walk func(n *yaml.Node, isKey bool)
	walk = func(n *yaml.Node, isKey bool) {
		switch n.Kind {
		case yaml.MappingNode:
			for i, c := range n.Content {
				walk(c, i%2 == 0)
			}
		case yaml.DocumentNode, yaml.SequenceNode:
			for _, c := range n.Content {
				walk(c, false)
			}
		case yaml.ScalarNode:
			if isKey || !strings.Contains(n.Value, "$") {
				return
			}
			out := interpRE.ReplaceAllStringFunc(n.Value, func(m string) string {
				if m == "$$" {
					return "$"
				}
				sub := interpRE.FindStringSubmatch(m)
				if v, ok := env(sub[1]); ok && v != "" {
					return v
				}
				if sub[2] != "" {
					return sub[3]
				}
				if !slices.Contains(missing, sub[1]) {
					missing = append(missing, sub[1])
				}
				return ""
			})
			if out == n.Value {
				return
			}
			n.Value = out
			if n.Style == 0 || n.Style == yaml.FlowStyle {
				// An unquoted scalar keeps YAML's typing after substitution
				// (workers: ${N} is a number), except that a substituted
				// value never turns into null.
				n.Tag = ""
				switch strings.ToLower(out) {
				case "", "~", "null":
					n.Tag = "!!str"
				}
				if strings.Contains(out, "\n") {
					n.Tag, n.Style = "!!str", yaml.LiteralStyle
				}
			}
		}
	}
	walk(&doc, false)
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("environment variables not set: %s", strings.Join(missing, ", "))
	}
	return yaml.Marshal(&doc)
}

// ApplyDefaults fills every unset field that has a default.
func (b *Boot) ApplyDefaults() {
	if b.Server.Listen == "" {
		b.Server.Listen = ":8080"
	}
	if b.Server.MetricsListen == "" {
		b.Server.MetricsListen = "127.0.0.1:9090"
	}
	if b.Server.Workers <= 0 {
		b.Server.Workers = 4
	}
	for i := range b.Server.Auth.Tokens {
		if b.Server.Auth.Tokens[i].Role == "" {
			b.Server.Auth.Tokens[i].Role = RoleOperator
		}
	}
	b.applyAlertDefaults()
	if o := b.Server.Auth.OIDC; o != nil && len(o.Scopes) == 0 {
		o.Scopes = []string{"openid", "email", "profile"}
	}
	if s := b.Chat.Slack; s != nil && s.Mode == "" {
		s.Mode = "socket"
	}
	if g := b.Forges.GitLab; g != nil && g.BaseURL == "" {
		g.BaseURL = "https://gitlab.com"
	}
	if b.Models.Gateway == "" {
		b.Models.Gateway = "embedded"
	}
	if b.Models.Providers.Ollama.URL == "" {
		b.Models.Providers.Ollama.URL = "http://localhost:11434"
	}
	if b.Sandbox.TTL == 0 {
		b.Sandbox.TTL = Duration(4 * time.Hour)
	}
	if b.Sandbox.SBX.Binary == "" {
		b.Sandbox.SBX.Binary = "sbx"
	}
	if b.Sandbox.Docker.Binary == "" {
		b.Sandbox.Docker.Binary = "docker"
	}
	if b.Sandbox.K8s.RuntimeClass == "" {
		b.Sandbox.K8s.RuntimeClass = "kata"
	}
	if b.Sandbox.Driver == DriverE2B {
		e := &b.Sandbox.E2B
		if e.Domain == "" {
			e.Domain = "e2b.app"
		}
		if e.APIURL == "" {
			e.APIURL = "https://api." + e.Domain
		}
		// On this driver an image is a template: the default one is the
		// image of kits that name none.
		if b.Sandbox.Image == "" {
			b.Sandbox.Image = e.Template
		}
	}
	p := &b.Sandbox.Proxy
	if p.Mode == "" {
		p.Mode = "embedded"
		if b.Sandbox.Driver == DriverK8s {
			p.Mode = "remote"
		}
	}
	if p.Listen == "" {
		p.Listen = ":3128"
	}
	if p.AdminListen == "" {
		p.AdminListen = ":3129"
	}
	if p.SyncTimeout <= 0 {
		p.SyncTimeout = Duration(30 * time.Second)
	}
	if p.MaxConnsPerSandbox == 0 {
		p.MaxConnsPerSandbox = 64
	}
	if p.IdleTimeout == 0 {
		p.IdleTimeout = Duration(5 * time.Minute)
	}
	if b.Defaults.MergePolicy == "" {
		b.Defaults.MergePolicy = MergeDraftOnly
	}
	if b.Seed.SkillsSource.Org == "" {
		b.Seed.SkillsSource.Org = "dashboard"
	}
	if b.Seed.SkillsSource.Repo == "" {
		b.Seed.SkillsSource.Repo = "git"
	}
	if b.Telemetry.ServiceName == "" {
		b.Telemetry.ServiceName = "kojo"
	}
}

// Validate reports every problem at once.
func (b *Boot) Validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if b.Server.PublicURL == "" {
		bad("server.public_url is required")
	} else if u, err := url.Parse(b.Server.PublicURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		bad("server.public_url %q is not an http(s) URL", b.Server.PublicURL)
	}
	if m := b.Server.MetricsListen; m != "off" && m != "" {
		if _, _, err := net.SplitHostPort(m); err != nil {
			bad("server.metrics_listen %q is not a host:port address or off", m)
		} else if samePort(m, b.Server.Listen) {
			bad("server.metrics_listen %q uses the port of server.listen; metrics need a port of their own", m)
		}
	}
	if o := b.Server.Auth.OIDC; o != nil {
		if o.Issuer == "" || o.ClientID == "" {
			bad("server.auth.oidc needs issuer and client_id")
		}
	} else if !b.Dev && len(b.Server.Auth.Tokens) == 0 {
		bad("server.auth: configure oidc or at least one token (a dashboard without sign-in needs dev: true)")
	}
	seen := map[string]bool{}
	for i, t := range b.Server.Auth.Tokens {
		switch {
		case t.Name == "" || t.Token == "":
			bad("server.auth.tokens[%d] needs name and token", i)
		case seen[t.Name]:
			bad("server.auth.tokens: duplicate name %q", t.Name)
		case len(t.Token) < 16:
			bad("server.auth.tokens[%s]: token is shorter than 16 characters", t.Name)
		}
		seen[t.Name] = true
		if !slices.Contains(Roles, t.Role) {
			bad("server.auth.tokens[%s]: unknown role %q (one of %s)", t.Name, t.Role, strings.Join(Roles, ", "))
		}
	}
	if b.Database.URL == "" {
		bad("database.url is required")
	}
	if b.Database.MaxConns < 0 || b.Database.MaxConns == 1 || b.Database.MaxConns == 2 {
		bad("database.max_conns is %d: use 0 for the default, or at least 3", b.Database.MaxConns)
	}

	if g := b.Forges.GitHub; g != nil {
		if g.AppID == "" || g.WebhookSecret == "" {
			bad("forges.github needs app_id and webhook_secret")
		}
		if (g.PrivateKeyFile == "") == (g.PrivateKey == "") {
			bad("forges.github needs exactly one of private_key_file and private_key")
		}
	}
	if g := b.Forges.GitLab; g != nil && (g.Token == "" || g.WebhookSecret == "") {
		bad("forges.gitlab needs token and webhook_secret")
	}
	if f := b.Forges.Forgejo; f != nil && (f.BaseURL == "" || f.Token == "" || f.WebhookSecret == "") {
		bad("forges.forgejo needs base_url, token and webhook_secret")
	}
	// A forge's host becomes the sandbox's allowlist entry and the host of
	// its clone credential, matched as written (asciiURLHost).
	forgeURLs := map[string]string{}
	if g := b.Forges.GitHub; g != nil {
		forgeURLs["github"] = g.BaseURL
	}
	if g := b.Forges.GitLab; g != nil {
		forgeURLs["gitlab"] = g.BaseURL
	}
	if f := b.Forges.Forgejo; f != nil {
		forgeURLs["forgejo"] = f.BaseURL
	}
	for _, name := range []string{"github", "gitlab", "forgejo"} {
		if err := asciiURLHost(forgeURLs[name]); err != nil {
			bad("forges.%s.base_url: %w", name, err)
		}
	}
	if f := b.Forges.Bitbucket; f != nil {
		if f.Workspace == "" || f.Token == "" || f.WebhookSecret == "" {
			bad("forges.bitbucket needs workspace, token and webhook_secret")
		} else if !workspaceRE.MatchString(f.Workspace) {
			bad("forges.bitbucket.workspace %q is not a workspace ID (the slug in bitbucket.org/<workspace>)", f.Workspace)
		}
	}
	if s := b.Chat.Slack; s != nil {
		switch s.Mode {
		case "socket":
			if s.BotToken == "" || s.AppToken == "" {
				bad("chat.slack in socket mode needs bot_token and app_token")
			}
		case "http":
			if s.BotToken == "" || s.SigningSecret == "" {
				bad("chat.slack in http mode needs bot_token and signing_secret")
			}
		default:
			bad("chat.slack.mode %q is not socket or http", s.Mode)
		}
	}
	if d := b.Chat.Discord; d != nil {
		// Discord's IDs (snowflakes) are numbers of up to 20 digits.
		isID := func(s string) bool { return s != "" && len(s) <= 20 && strings.Trim(s, "0123456789") == "" }
		ids := func(m map[string]string) []string {
			out := make([]string, 0, len(m))
			for id := range m {
				out = append(out, id)
			}
			sort.Strings(out)
			return out
		}
		if d.BotToken == "" || d.GuildID == "" {
			bad("chat.discord needs bot_token and guild_id")
		}
		if d.GuildID != "" && !isID(d.GuildID) {
			bad("chat.discord.guild_id %q is not a Discord ID (digits only)", d.GuildID)
		}
		if d.ApplicationID != "" && !isID(d.ApplicationID) {
			bad("chat.discord.application_id %q is not a Discord ID (digits only)", d.ApplicationID)
		}
		for _, id := range ids(d.Roles) {
			if !isID(id) {
				bad("chat.discord.roles: %q is not a Discord role ID (digits only)", id)
			}
			if role := d.Roles[id]; !slices.Contains(Roles, role) {
				bad("chat.discord.roles: role %s is mapped to %q, which is not a kōjō role (want one of %s)", id, role, strings.Join(Roles, ", "))
			}
		}
		for _, id := range ids(d.Users) {
			if !isID(id) {
				bad("chat.discord.users: %q is not a Discord user ID (digits only)", id)
			}
			if email := d.Users[id]; !strings.Contains(email, "@") {
				bad("chat.discord.users: user %s is mapped to %q, which is not an email address", id, email)
			}
		}
		if d.APIURL != "" {
			if u, err := url.Parse(d.APIURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				bad("chat.discord.api_url %q is not an http(s) URL", d.APIURL)
			}
		}
	}
	if t := b.Chat.Teams; t != nil {
		if t.AppID == "" || t.AppPassword == "" {
			bad("chat.teams needs app_id and app_password")
		}
		if t.TenantID == "" && len(t.AllowedTenants) == 0 {
			bad("chat.teams needs tenant_id (a single-tenant bot registration) or allowed_tenants (a multi-tenant one)")
		}
		if t.TextFormat != "" && t.TextFormat != "extendedmarkdown" && t.TextFormat != "markdown" {
			bad("chat.teams.text_format %q is not extendedmarkdown or markdown", t.TextFormat)
		}
		// Teams only calls an HTTPS endpoint, and the bot's password and
		// token travel to the URLs below. Plain HTTP is for mocks.
		if !b.Dev && !strings.HasPrefix(b.Server.PublicURL, "https://") {
			bad("chat.teams needs an https server.public_url: Teams calls %s/teams/messages", strings.TrimRight(b.Server.PublicURL, "/"))
		}
		for _, f := range []struct{ name, value string }{
			{"service_url", t.ServiceURL}, {"login_url", t.LoginURL}, {"openid_metadata_url", t.OpenIDMetadataURL},
		} {
			if f.value == "" {
				continue
			}
			u, err := url.Parse(f.value)
			switch {
			case err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https"):
				bad("chat.teams.%s %q is not an http(s) URL", f.name, f.value)
			case u.Scheme != "https" && !b.Dev:
				bad("chat.teams.%s %q must be https (http needs dev: true)", f.name, f.value)
			}
		}
	}
	if m := b.Chat.Mattermost; m != nil {
		if m.URL == "" || m.Token == "" {
			bad("chat.mattermost needs url and token")
		}
		if m.URL != "" {
			if u, err := url.Parse(m.URL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				bad("chat.mattermost.url %q is not an http(s) URL", m.URL)
			}
		}
		if m.ActionSecret != "" && len(m.ActionSecret) < 16 {
			bad("chat.mattermost.action_secret is shorter than 16 characters: use a random value, such as the output of `openssl rand -hex 32`")
		}
	}
	errs = append(errs, b.validateTrackers()...)
	errs = append(errs, b.validateAlerts()...)
	errs = append(errs, b.validateCredentials()...)
	errs = append(errs, b.validateSecrets()...)

	if b.Models.Gateway != "embedded" {
		if u, err := url.Parse(b.Models.Gateway); err != nil || u.Host == "" {
			bad("models.gateway %q is neither \"embedded\" nor a URL", b.Models.Gateway)
		}
	}
	for _, name := range []string{"fast", "strong"} {
		if _, ok := b.Models.Tiers[name]; !ok {
			bad("models.tiers.%s is required (the built-in skills use the fast and strong tiers)", name)
		}
	}
	for name, t := range b.Models.Tiers {
		if err := validateModel(b.Models.Gateway, t.Provider, t.Model); err != nil {
			bad("models.tiers.%s: %w", name, err)
		}
		for i, f := range t.Fallbacks {
			if err := validateModel(b.Models.Gateway, f.Provider, f.Model); err != nil {
				bad("models.tiers.%s.fallbacks[%d]: %w", name, i, err)
			}
		}
	}
	if anyMock(b.Models.Tiers) && !allMock(b.Models.Tiers) {
		bad("models.tiers: the mock provider cannot be mixed with real providers")
	}
	if anyMock(b.Models.Tiers) && b.Models.Recordings == "" {
		bad("models.recordings is required with the mock provider")
	}
	if b.Models.Budgets.PerSessionUSD < 0 || b.Models.Budgets.PerDayUSD < 0 || b.Models.Budgets.PerMonthUSD < 0 {
		bad("models.budgets cannot be negative")
	}
	if e := b.Models.Embedder; e != nil {
		if err := validateModel(b.Models.Gateway, e.Provider, e.Model); err != nil {
			bad("models.embedder: %w", err)
		}
	}
	for _, err := range validateProviders(b.Models.Providers) {
		bad("models.providers.%w", err)
	}

	switch b.Sandbox.Driver {
	case DriverSBX, DriverK8s:
	case DriverE2B:
		e := b.Sandbox.E2B
		if e.APIKey == "" {
			bad("sandbox.e2b.api_key is required with the e2b driver")
		}
		if e.Template == "" && b.Sandbox.Image == "" {
			bad("sandbox.e2b.template is required with the e2b driver: the template sandboxes are created from (on this driver a kit's image is a template name or ID)")
		}
		for key, raw := range map[string]string{"api_url": e.APIURL, "sandbox_url": e.SandboxURL} {
			if raw == "" {
				continue
			}
			if u, err := url.Parse(raw); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				bad("sandbox.e2b.%s %q is not an http(s) URL", key, raw)
			}
		}
	case DriverDocker, DriverFake:
		if !b.Dev {
			bad("sandbox.driver %s does not isolate untrusted code: it needs dev: true", b.Sandbox.Driver)
		}
	case "":
		bad("sandbox.driver is required (sbx, k8s or e2b)")
	default:
		bad("sandbox.driver %q is unknown (sbx, k8s, e2b; docker and fake with dev: true)", b.Sandbox.Driver)
	}
	if err := b.Sandbox.MaxResources.Validate(); err != nil {
		bad("sandbox.max_resources: %w", err)
	}
	if b.Sandbox.K8s.UnschedulableTimeout < 0 {
		bad("sandbox.k8s.unschedulable_timeout cannot be negative")
	}
	p := b.Sandbox.Proxy
	switch p.Mode {
	case "embedded":
		if b.Sandbox.Driver == DriverK8s && p.AdvertiseURL == "" {
			bad("sandbox.proxy.advertise_url is required when the k8s driver uses the embedded proxy")
		}
		if b.Sandbox.Driver == DriverE2B && p.AdvertiseURL == "" {
			bad("sandbox.proxy.advertise_url is required with the e2b driver: the address under which the service's sandboxes reach kojo-proxy (http://host:port)")
		}
	case "remote":
		if (p.AdminURL == "" && len(p.AdminURLs) == 0) || p.AdminToken == "" {
			bad("sandbox.proxy in remote mode needs admin_url (or admin_urls) and admin_token")
		}
		if p.AdminURL != "" && len(p.AdminURLs) > 0 {
			bad("sandbox.proxy sets both admin_url and admin_urls: use admin_url for one replica or a name to resolve, admin_urls for a list")
		}
		for _, raw := range append([]string{p.AdminURL}, p.AdminURLs...) {
			if u, err := url.Parse(raw); raw != "" && (err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "") {
				bad("sandbox.proxy admin URL %q is not an http or https URL", raw)
			}
		}
		switch p.AdminDiscovery {
		case "":
		case "dns":
			if p.AdminURL == "" {
				bad("sandbox.proxy.admin_discovery dns resolves the host of admin_url, which is not set")
			}
		default:
			bad("sandbox.proxy.admin_discovery %q is not empty or dns", p.AdminDiscovery)
		}
		// Sandboxes trust one CA, and their requests land on any replica.
		if (p.AdminDiscovery == "dns" || len(p.AdminURLs) > 1) && p.CACertFile == "" {
			bad("sandbox.proxy runs several replicas (admin_discovery dns or admin_urls), which must all sign with the same CA: set ca_cert_file and ca_key_file to files every replica reads")
		}
	default:
		bad("sandbox.proxy.mode %q is not embedded or remote", p.Mode)
	}
	errs = append(errs, p.problems()...)

	if !slices.Contains([]string{MergeDraftOnly, MergeAsk, MergeAuto}, b.Defaults.MergePolicy) {
		bad("defaults.merge_policy %q is not draft_only, ask or auto_merge", b.Defaults.MergePolicy)
	}
	for scope, v := range map[string]string{"org": b.Seed.SkillsSource.Org, "repo": b.Seed.SkillsSource.Repo} {
		if v != "dashboard" && v != "git" {
			bad("seed.skills_source.%s %q is not dashboard or git", scope, v)
		}
	}
	if b.Seed.SkillsSource.Org == "git" && b.Defaults.SkillsRepo == "" {
		bad("seed.skills_source.org is git, so defaults.skills_repo must name the repository of org-level skills (forge/owner/name)")
	}
	if r := b.Seed.Activation.MinEvalPassRate; r < 0 || r > 1 {
		bad("seed.activation.min_eval_pass_rate must be between 0 and 1")
	}
	return errors.Join(errs...)
}

// samePort reports whether two listen addresses would compete for one
// socket: the same port on the same host, or on any host when either binds
// every address.
func samePort(a, b string) bool {
	ha, pa, errA := net.SplitHostPort(a)
	hb, pb, errB := net.SplitHostPort(b)
	if errA != nil || errB != nil || pa != pb {
		return false
	}
	wildcard := func(h string) bool { return h == "" || h == "0.0.0.0" || h == "::" }
	return ha == hb || wildcard(ha) || wildcard(hb)
}

func validateModel(gateway, provider, model string) error {
	if model == "" {
		return errors.New("model is required")
	}
	if gateway != "embedded" {
		return nil // an external gateway routes on the model name alone
	}
	if !slices.Contains(ModelProviders, provider) {
		return fmt.Errorf("unknown provider %q (one of %s; reach others through an external gateway)",
			provider, strings.Join(ModelProviders, ", "))
	}
	return nil
}

var (
	// awsRegionRE matches us-east-1, eu-central-2, us-gov-west-1, cn-north-1.
	awsRegionRE = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
	// gcpLocationRE matches us-central1, europe-west4, us, eu and global.
	gcpLocationRE = regexp.MustCompile(`^[a-z][a-z0-9-]*[a-z0-9]$`)
	// gcpProjectRE matches project IDs, including the legacy domain-scoped
	// ones (example.com:project).
	gcpProjectRE = regexp.MustCompile(`^([a-z0-9.-]+:)?[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
)

// validateProviders checks the settings of the providers that have more
// than a key. Values that are not set here may come from the environment,
// so their absence is not an error: a tier that needs them fails at call
// time and in kojo doctor.
func validateProviders(p Providers) []error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	v := p.VertexAI
	if v.Project != "" && !gcpProjectRE.MatchString(v.Project) {
		bad("vertexai.project %q is not a Google Cloud project ID", v.Project)
	}
	if v.Location != "" && !gcpLocationRE.MatchString(v.Location) {
		bad("vertexai.location %q is not a Google Cloud location such as us-central1, europe-west4, us, eu or global", v.Location)
	}
	if v.BaseURL != "" {
		if err := ProviderURL(v.BaseURL); err != nil {
			bad("vertexai.base_url: %w", err)
		}
	}

	if e := p.Azure.Endpoint; e != "" {
		if err := ProviderURL(e); err != nil {
			bad("azure.endpoint: %w", err)
		}
	}

	br := p.Bedrock
	if br.Region != "" && !awsRegionRE.MatchString(br.Region) {
		bad("bedrock.region %q is not an AWS region such as us-east-1", br.Region)
	}
	if br.Endpoint != "" {
		if err := ProviderURL(br.Endpoint); err != nil {
			bad("bedrock.endpoint: %w", err)
		}
	}
	return errs
}

// ProviderURL checks a model provider's endpoint: an absolute URL with no
// query or fragment. Requests to it carry a credential, so https is required
// except on a loopback host (a local proxy or a test server). The model
// gateway applies it to an endpoint that comes from the environment.
func ProviderURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("%q is not an absolute http(s) URL", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q has a query or a fragment", raw)
	}
	if u.Scheme == "http" && !loopbackHost(u.Hostname()) {
		return fmt.Errorf("%q must use https: requests to it carry a credential (http is accepted on a loopback host only)", raw)
	}
	return nil
}

// loopbackHost reports whether host is localhost, in any case of A to Z
// (netguard.LowerASCII: "localhoſt" is not it), or a loopback address.
func loopbackHost(host string) bool {
	if netguard.LowerASCII(host) == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func anyMock(tiers map[string]Tier) bool {
	for _, t := range tiers {
		if t.Provider == "mock" {
			return true
		}
	}
	return false
}

func allMock(tiers map[string]Tier) bool {
	for _, t := range tiers {
		if t.Provider != "mock" {
			return false
		}
	}
	return true
}

var dbPasswordRE = regexp.MustCompile(`(://[^:/@]*:).*@`)

// ForgeNames lists the configured forges.
func (b *Boot) ForgeNames() []string {
	var out []string
	if b.Forges.GitHub != nil {
		out = append(out, "github")
	}
	if b.Forges.GitLab != nil {
		out = append(out, "gitlab")
	}
	if b.Forges.Forgejo != nil {
		out = append(out, "forgejo")
	}
	if b.Forges.Bitbucket != nil {
		out = append(out, "bitbucket")
	}
	return out
}

// workspaceRE matches a Bitbucket workspace ID.
var workspaceRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// Redacted returns a copy with every secret replaced, safe to print.
func (b *Boot) Redacted() *Boot {
	c := *b
	mask := func(s *string) {
		if *s != "" {
			*s = "***"
		}
	}
	c.Server.Auth.Tokens = slices.Clone(b.Server.Auth.Tokens)
	for i := range c.Server.Auth.Tokens {
		mask(&c.Server.Auth.Tokens[i].Token)
	}
	mask(&c.Server.Auth.SessionSecret)
	mask(&c.Secrets.Key)
	c.Secrets.PreviousKeys = slices.Clone(b.Secrets.PreviousKeys)
	for i := range c.Secrets.PreviousKeys {
		mask(&c.Secrets.PreviousKeys[i])
	}
	if b.Server.Auth.OIDC != nil {
		o := *b.Server.Auth.OIDC
		mask(&o.ClientSecret)
		c.Server.Auth.OIDC = &o
	}
	// Masked by pattern, not by parsing: a password may hold characters
	// that make the URL unparseable.
	c.Database.URL = dbPasswordRE.ReplaceAllString(c.Database.URL, "${1}***@")
	if b.Forges.GitHub != nil {
		g := *b.Forges.GitHub
		mask(&g.PrivateKey)
		mask(&g.WebhookSecret)
		c.Forges.GitHub = &g
	}
	if b.Forges.GitLab != nil {
		g := *b.Forges.GitLab
		mask(&g.Token)
		mask(&g.WebhookSecret)
		c.Forges.GitLab = &g
	}
	if b.Forges.Forgejo != nil {
		f := *b.Forges.Forgejo
		mask(&f.Token)
		mask(&f.WebhookSecret)
		c.Forges.Forgejo = &f
	}
	if b.Forges.Bitbucket != nil {
		f := *b.Forges.Bitbucket
		mask(&f.Token)
		mask(&f.WebhookSecret)
		c.Forges.Bitbucket = &f
	}
	if b.Chat.Slack != nil {
		s := *b.Chat.Slack
		mask(&s.BotToken)
		mask(&s.AppToken)
		mask(&s.SigningSecret)
		c.Chat.Slack = &s
	}
	if b.Chat.Discord != nil {
		d := *b.Chat.Discord
		mask(&d.BotToken)
		c.Chat.Discord = &d
	}
	if b.Chat.Teams != nil {
		t := *b.Chat.Teams
		mask(&t.AppPassword)
		c.Chat.Teams = &t
	}
	if b.Chat.Mattermost != nil {
		m := *b.Chat.Mattermost
		mask(&m.Token)
		mask(&m.ActionSecret)
		c.Chat.Mattermost = &m
	}
	c.Trackers = b.Trackers.redacted(mask)
	c.Alerts = b.Alerts.redacted(mask)
	if b.Credentials != nil {
		c.Credentials = make(map[string]NamedCredential, len(b.Credentials))
		for n, nc := range b.Credentials {
			mask(&nc.Value)
			c.Credentials[n] = nc
		}
	}
	mask(&c.Models.GatewayAPIKey)
	mask(&c.Models.Providers.Anthropic.APIKey)
	mask(&c.Models.Providers.OpenAI.APIKey)
	mask(&c.Models.Providers.GoogleAI.APIKey)
	mask(&c.Models.Providers.Azure.APIKey)
	mask(&c.Models.Providers.OpenRouter.APIKey)
	mask(&c.Sandbox.E2B.APIKey)
	mask(&c.Sandbox.Proxy.AdminToken)
	return &c
}
