package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/store"
)

// ObjMCP is MCPSettings: the external MCP servers skills may use. It is an
// org object; a repository's object adds servers or replaces one by name.
const ObjMCP = "settings/mcp"

// ReservedMCPName is the name of kōjō's own server in the MCP configuration
// it gives a coding-agent CLI, so no listed server may take it.
const ReservedMCPName = "kojo"

// Bounds of a server's settings.
const (
	DefaultMCPTimeout   = time.Minute
	MaxMCPTimeout       = 10 * time.Minute
	DefaultMCPMaxResult = 64 << 10
	MaxMCPMaxResult     = 1 << 20
)

var (
	// MCPNameRE is a server's name, and the prefix of its tools.
	MCPNameRE = regexp.MustCompile(`^[a-z0-9-]{1,20}$`)
	// SkillNameRE is the name of a skill; skills.Skill.Validate applies it.
	SkillNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

	mcpEnvNameRE = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
)

// MCPSettings lists MCP servers by name.
type MCPSettings struct {
	Servers map[string]MCPServer `json:"servers,omitempty" yaml:"servers,omitempty"`
	// repo names the servers whose entry comes from the repository's own
	// object, in the settings a repository's sessions read (MergeMCP sets
	// it). Every other entry is the organization's.
	repo map[string]bool
}

// MCPServer is one server. Exactly one of URL (a remote server kōjō
// connects to) and Command (a local one, run in the session's sandbox) is set.
type MCPServer struct {
	URL string `json:"url,omitempty" yaml:"url,omitempty"`
	// Credential names an entry of kojo.yaml's credentials, whose header
	// kōjō adds to requests to URL. The day-2 object cannot see kojo.yaml,
	// so only the name's shape is checked here. It and OAuth exclude each
	// other.
	Credential string `json:"credential,omitempty" yaml:"credential,omitempty"`
	// OAuth signs kōjō in to the server with OAuth (MCPOAuth).
	OAuth *MCPOAuth `json:"oauth,omitempty" yaml:"oauth,omitempty"`
	// ClientCert names a kojo.yaml credential of type client_cert, whose
	// certificate goes to URL's own origin and to nothing else. It may stand
	// beside Credential or OAuth. As for Credential, only the name's shape
	// is checked here.
	ClientCert string   `json:"client_cert,omitempty" yaml:"client_cert,omitempty"`
	Command    []string `json:"command,omitempty" yaml:"command,omitempty"`
	// Env is the environment of a Command server.
	Env map[string]MCPEnv `json:"env,omitempty" yaml:"env,omitempty"`
	// Egress is hosts a Command server may reach.
	Egress []string `json:"egress,omitempty" yaml:"egress,omitempty"`
	// Tools lists the tool names offered, or "*". Required.
	Tools []string `json:"tools" yaml:"tools"`
	// Skills names the skills that may use the server, or "*", and no
	// other skill may. Without it, the server goes to the skills whose own
	// front matter names it. A name in the organization's object does not
	// cover a skill from a repository's .factory directory (ForSkill).
	Skills []string `json:"skills,omitempty" yaml:"skills,omitempty"`
	// Timeout bounds one call (default 60s, at most 10m).
	Timeout Duration `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	// MaxResultBytes bounds a call's result (default 64 KiB, at most 1 MiB).
	MaxResultBytes int `json:"max_result_bytes,omitempty" yaml:"max_result_bytes,omitempty"`
}

// The grants of an oauth block (MCPOAuth.Grant).
const (
	// GrantAuthorizationCode is the default: an admin signs in.
	GrantAuthorizationCode = "authorization_code"
	// GrantClientCredentials gets a token with a client's own secret, and
	// nobody signs in.
	GrantClientCredentials = "client_credentials"
)

// How kōjō registers itself as an OAuth client when an oauth block names
// none (MCPOAuth.Registration).
const (
	// RegistrationAuto is the default: a client ID metadata document when
	// the authorization server reads them, else dynamic registration.
	RegistrationAuto = "auto"
	// RegistrationDocument is a client ID metadata document only.
	RegistrationDocument = "document"
	// RegistrationDynamic is dynamic client registration only.
	RegistrationDynamic = "dynamic"
)

// Bounds of an oauth block.
const (
	// maxOAuthValue bounds the issuer, a client ID and the resource a
	// sign-in is for, which a sign-in's flow state carries.
	maxOAuthValue = 512
	// maxOAuthScope bounds one scope.
	maxOAuthScope = 128
)

// oauthScopeRE is one OAuth scope (RFC 6749 §3.3): printable ASCII but
// the space, '"' and '\'.
var oauthScopeRE = regexp.MustCompile(`^[\x21\x23-\x5B\x5D-\x7E]+$`)

// MCPOAuth is how kōjō signs in to a url server with OAuth. It holds no
// secret: a client secret is in kojo.yaml, under the credential Client
// names. An empty block is an admin's sign-in, with kōjō registering
// itself as a client.
type MCPOAuth struct {
	// Grant is authorization_code (the default) or client_credentials.
	Grant string `json:"grant,omitempty" yaml:"grant,omitempty"`
	// ClientID is a public client registered by hand, with no secret.
	ClientID string `json:"client_id,omitempty" yaml:"client_id,omitempty"`
	// Client names a kojo.yaml credential of type oauth_client: a client
	// with a secret, registered by hand. Required for client_credentials;
	// it excludes ClientID.
	Client string `json:"client,omitempty" yaml:"client,omitempty"`
	// Scopes are exactly the scopes to ask for. Without them, what the
	// server and its authorization server name is asked for.
	Scopes []string `json:"scopes,omitempty" yaml:"scopes,omitempty"`
	// Issuer is the authorization server, for a server that does not name
	// one.
	Issuer string `json:"issuer,omitempty" yaml:"issuer,omitempty"`
	// Registration is how kōjō registers itself when neither Client nor
	// ClientID is set: auto (the default), document or dynamic.
	Registration string `json:"registration,omitempty" yaml:"registration,omitempty"`
}

// GrantOrDefault is the block's grant: authorization_code when it names
// none, or when there is no block.
func (o *MCPOAuth) GrantOrDefault() string {
	if o == nil || o.Grant == "" {
		return GrantAuthorizationCode
	}
	return o.Grant
}

// RegistrationOrDefault is the block's registration: auto when it names
// none, or when there is no block. It applies only without Client and
// ClientID.
func (o *MCPOAuth) RegistrationOrDefault() string {
	if o == nil || o.Registration == "" {
		return RegistrationAuto
	}
	return o.Registration
}

// NamedMCPServer is a server with its name.
type NamedMCPServer struct {
	Name string
	MCPServer
}

// MCPEnv is one environment variable of a Command server: a plain string, or
// {credential: <name>, hosts: [<host>, …]}, which the sandbox sees as the
// credential's placeholder. kojo-proxy sets the credential on Hosts only,
// each of which must be one of the server's egress entries, as a kit's
// credentials[].hosts must be in its egress.allow.
type MCPEnv struct {
	Value      string
	Credential string
	Hosts      []string
}

type mcpEnvObject struct {
	Credential string   `json:"credential" yaml:"credential"`
	Hosts      []string `json:"hosts,omitempty" yaml:"hosts,omitempty"`
}

// mcpEnvKeys are the keys of an env value's object form.
var mcpEnvKeys = []string{"credential", "hosts"}

// UnmarshalJSON reads a string or {"credential": "<name>", "hosts": [...]}.
// The object form without a credential is refused.
func (e *MCPEnv) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*e = MCPEnv{Value: s}
		return nil
	}
	if len(b) > 0 && b[0] == '{' {
		var o mcpEnvObject
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&o); err != nil {
			return err
		}
		if o.Credential == "" {
			return errNoEnvCredential
		}
		*e = MCPEnv{Credential: o.Credential, Hosts: o.Hosts}
		return nil
	}
	return errors.New("an env value is a string or {credential: <name>, hosts: [<host>, …]}")
}

// errNoEnvCredential refuses the object form without a credential's name:
// decoded, it would be an empty plain value.
var errNoEnvCredential = errors.New("an env value written as an object names a credential: {credential: <name>, hosts: [<host>, …]}")

// MarshalJSON writes a plain value as a string and a credential as an object.
func (e MCPEnv) MarshalJSON() ([]byte, error) {
	if e.Credential != "" || len(e.Hosts) > 0 {
		return json.Marshal(mcpEnvObject{Credential: e.Credential, Hosts: e.Hosts})
	}
	return json.Marshal(e.Value)
}

// UnmarshalYAML reads a string or a mapping with the keys credential and
// hosts. Any other key is refused: a misspelt hosts would otherwise be
// dropped without a word.
func (e *MCPEnv) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		var s string
		if err := n.Decode(&s); err != nil {
			return err
		}
		*e = MCPEnv{Value: s}
		return nil
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if k := n.Content[i]; !slices.Contains(mcpEnvKeys, k.Value) {
				return fmt.Errorf("line %d: an env value's keys are credential and hosts, not %q", k.Line, k.Value)
			}
		}
		var o mcpEnvObject
		if err := n.Decode(&o); err != nil {
			return err
		}
		if o.Credential == "" {
			return fmt.Errorf("line %d: %w", n.Line, errNoEnvCredential)
		}
		*e = MCPEnv{Credential: o.Credential, Hosts: o.Hosts}
		return nil
	}
	return fmt.Errorf("line %d: an env value is a string or {credential: <name>, hosts: [<host>, …]}", n.Line)
}

// MarshalYAML writes a plain value as a string and a credential as a mapping.
func (e MCPEnv) MarshalYAML() (any, error) {
	if e.Credential != "" || len(e.Hosts) > 0 {
		return mcpEnvObject{Credential: e.Credential, Hosts: e.Hosts}, nil
	}
	return e.Value, nil
}

// sortedServerNames makes validation errors come out in the same order each time.
func (s MCPSettings) sortedServerNames() []string {
	names := make([]string, 0, len(s.Servers))
	for n := range s.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Validate checks every server, in name order.
func (s MCPSettings) Validate() error {
	var errs []error
	for _, name := range s.sortedServerNames() {
		if !MCPNameRE.MatchString(name) {
			errs = append(errs, fmt.Errorf("servers: %q is not a server name (lowercase letters, digits and dashes, 1 to 20)", name))
			continue
		}
		if name == ReservedMCPName {
			errs = append(errs, fmt.Errorf("servers: %q is reserved: it is kōjō's own server in a coding-agent CLI's MCP configuration", name))
			continue
		}
		if err := s.Servers[name].validate(); err != nil {
			errs = append(errs, fmt.Errorf("servers.%s: %w", name, err))
		}
		errs = append(errs, s.Servers[name].validateLogin(name)...)
	}
	return errors.Join(errs...)
}

// validateLogin checks oauth and client_cert; each error names its field
// as servers.<name>.<field>. Whether a named credential exists and has the
// right type, and whether the issuer is https, are checked where kojo.yaml
// and dev mode are visible (the dial and doctor).
func (s MCPServer) validateLogin(name string) []error {
	var errs []error
	at := func(field string) string { return "servers." + name + "." + field }
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if s.ClientCert != "" {
		switch {
		case len(s.Command) > 0:
			bad("%s is for a url server", at("client_cert"))
		case !credentialNameRE.MatchString(s.ClientCert):
			bad("%s %q is not a credential name", at("client_cert"), s.ClientCert)
		}
	}
	o := s.OAuth
	if o == nil {
		return errs
	}
	if len(s.Command) > 0 {
		bad("%s is for a url server; a command server names credentials in env", at("oauth"))
		return errs
	}
	if s.Credential != "" {
		bad("%s and %s exclude each other: a server gets a credential or signs in with OAuth", at("credential"), at("oauth"))
	}
	if n := len(s.Resource()); n > maxOAuthValue {
		bad("%s is %d bytes without its query and fragment, the address a sign-in is for: at most %d with oauth", at("url"), n, maxOAuthValue)
	}
	if u, err := url.Parse(s.URL); err == nil && u.User != nil {
		bad("%s holds a user name or password: with oauth it is the address a sign-in is for, which the authorization server is sent", at("url"))
	}
	switch o.GrantOrDefault() {
	case GrantAuthorizationCode:
	case GrantClientCredentials:
		if o.Client == "" {
			bad("%s is required for grant client_credentials: the name of a kojo.yaml credential of type oauth_client", at("oauth.client"))
		}
	default:
		bad("%s %q is not a grant: %s or %s", at("oauth.grant"), o.Grant, GrantAuthorizationCode, GrantClientCredentials)
	}
	if o.Client != "" && !credentialNameRE.MatchString(o.Client) {
		bad("%s %q is not a credential name", at("oauth.client"), o.Client)
	}
	switch id := o.ClientID; {
	case id == "":
	case strings.TrimSpace(id) == "":
		bad("%s is only white space", at("oauth.client_id"))
	case len(id) > maxOAuthValue:
		bad("%s is %d bytes: at most %d", at("oauth.client_id"), len(id), maxOAuthValue)
	case hasControl(id):
		bad("%s contains a control character", at("oauth.client_id"))
	}
	if o.Client != "" && o.ClientID != "" {
		bad("%s and %s exclude each other: client names a client with a secret in kojo.yaml, client_id a public one", at("oauth.client"), at("oauth.client_id"))
	}
	switch o.RegistrationOrDefault() {
	case RegistrationAuto, RegistrationDocument, RegistrationDynamic:
		if o.Registration != "" && (o.Client != "" || o.ClientID != "") {
			bad("%s is for a server without oauth.client or oauth.client_id: it says how kōjō registers itself when no client is named", at("oauth.registration"))
		}
	default:
		bad("%s %q is not a registration: %s, %s or %s", at("oauth.registration"), o.Registration, RegistrationAuto, RegistrationDocument, RegistrationDynamic)
	}
	for i, sc := range o.Scopes {
		if len(sc) > maxOAuthScope || !oauthScopeRE.MatchString(sc) {
			bad("%s is not an OAuth scope: 1 to %d printable ASCII characters but the space, '\"' and '\\'", at(fmt.Sprintf("oauth.scopes[%d]", i)), maxOAuthScope)
		}
	}
	if o.Issuer != "" {
		// The value is not quoted: it may hold a password.
		u, err := url.Parse(o.Issuer)
		switch {
		case len(o.Issuer) > maxOAuthValue:
			bad("%s is %d bytes: at most %d", at("oauth.issuer"), len(o.Issuer), maxOAuthValue)
		case err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http"):
			bad("%s is not an http(s) URL", at("oauth.issuer"))
		case u.User != nil:
			bad("%s holds a user name or password, which an issuer does not have", at("oauth.issuer"))
		case strings.ContainsAny(o.Issuer, "?#"):
			bad("%s has a query or a fragment, which an issuer does not have", at("oauth.issuer"))
		default:
			if err := asciiURLHost(o.Issuer); err != nil {
				bad("%s: %s", at("oauth.issuer"), err)
			}
		}
	}
	return errs
}

// Resource is the address a sign-in to the server is for: its url without
// query or fragment. A command server has none.
func (s MCPServer) Resource() string {
	if i := strings.IndexAny(s.URL, "?#"); i >= 0 {
		return s.URL[:i]
	}
	return s.URL
}

// LoginKind says how kōjō signs in to the server: none, credential (a
// kojo.yaml credential), oauth (an admin's sign-in) or client_credentials.
// A client certificate is no login of its own. A command server, which
// validation lets have none of them, has none.
func (s MCPServer) LoginKind() string {
	switch {
	case s.OAuth != nil && s.OAuth.GrantOrDefault() == GrantClientCredentials:
		return "client_credentials"
	case s.OAuth != nil:
		return "oauth"
	case s.Credential != "":
		return "credential"
	}
	return "none"
}

func (s MCPServer) validate() error {
	var errs []error
	switch {
	case s.URL != "" && len(s.Command) > 0:
		errs = append(errs, errors.New("url and command are exclusive: a server is remote or local"))
	case s.URL == "" && len(s.Command) == 0:
		errs = append(errs, errors.New("url or command is required"))
	}
	if s.URL != "" {
		if u, err := url.Parse(s.URL); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			// The address is not repeated: it can hold a user and a password.
			errs = append(errs, errors.New("url is not an http(s) URL"))
		} else if err := asciiURLHost(s.URL); err != nil {
			errs = append(errs, fmt.Errorf("url: %w", err))
		}
		if len(s.Env) > 0 {
			errs = append(errs, errors.New("env is for a command server"))
		}
		if len(s.Egress) > 0 {
			errs = append(errs, errors.New("egress is for a command server"))
		}
	}
	if len(s.Command) > 0 {
		if s.Credential != "" {
			errs = append(errs, errors.New("credential is for a url server; a command server names credentials in env"))
		}
		for i, c := range s.Command {
			if c == "" {
				errs = append(errs, fmt.Errorf("command[%d] is empty", i))
			}
		}
	}
	if s.Credential != "" && !credentialNameRE.MatchString(s.Credential) {
		errs = append(errs, fmt.Errorf("credential %q is not a credential name", s.Credential))
	}
	envNames := make([]string, 0, len(s.Env))
	for n := range s.Env {
		envNames = append(envNames, n)
	}
	sort.Strings(envNames)
	for _, n := range envNames {
		e := s.Env[n]
		switch {
		case !mcpEnvNameRE.MatchString(n):
			errs = append(errs, fmt.Errorf("env: %q is not an environment variable name (A-Z, 0-9, _)", n))
		case strings.HasPrefix(n, "KOJO_"):
			errs = append(errs, fmt.Errorf("env: %q is reserved: KOJO_ names belong to kōjō", n))
		case e.Value != "" && e.Credential != "":
			errs = append(errs, fmt.Errorf("env.%s: a value or a credential, not both", n))
		case e.Credential != "" && !credentialNameRE.MatchString(e.Credential):
			errs = append(errs, fmt.Errorf("env.%s: %q is not a credential name", n, e.Credential))
		case e.Credential == "" && len(e.Hosts) > 0:
			errs = append(errs, fmt.Errorf("env.%s: hosts is for a credential", n))
		case e.Credential != "" && len(e.Hosts) == 0:
			errs = append(errs, fmt.Errorf("env.%s: hosts is required: the egress hosts kojo-proxy may set the credential %s on", n, e.Credential))
		case e.Credential != "":
			for _, h := range e.Hosts {
				switch err := ValidHostPattern(h); {
				case err != nil:
					errs = append(errs, fmt.Errorf("env.%s.hosts: %w", n, err))
				case !HostAllowed(s.Egress, h):
					errs = append(errs, fmt.Errorf("env.%s: the credential %s is for host %s, which is not in egress", n, e.Credential, h))
				}
			}
		}
	}
	for _, h := range s.Egress {
		if err := ValidHostPattern(h); err != nil {
			errs = append(errs, fmt.Errorf("egress: %w", err))
		}
	}
	if len(s.Tools) == 0 {
		errs = append(errs, errors.New(`tools is required: list the tool names offered, or ["*"]`))
	}
	for i, t := range s.Tools {
		if t == "" {
			errs = append(errs, fmt.Errorf("tools[%d] is empty", i))
		}
	}
	for i, k := range s.Skills {
		if k != "*" && !SkillNameRE.MatchString(k) {
			errs = append(errs, fmt.Errorf(`skills[%d]: %q is not a skill name or "*"`, i, k))
		}
	}
	if s.Timeout.D() < 0 || s.Timeout.D() > MaxMCPTimeout {
		errs = append(errs, fmt.Errorf("timeout %s is outside 0 to %s", s.Timeout.D(), MaxMCPTimeout))
	}
	if s.MaxResultBytes < 0 || s.MaxResultBytes > MaxMCPMaxResult {
		errs = append(errs, fmt.Errorf("max_result_bytes %d is outside 0 to %d", s.MaxResultBytes, MaxMCPMaxResult))
	}
	return errors.Join(errs...)
}

// MergeMCP lays a repository's servers over the org's: each is added, or
// replaces the org's server of that name whole. The result knows which
// entries are the repository's own.
func MergeMCP(org, repo MCPSettings) MCPSettings {
	if len(org.Servers)+len(repo.Servers) == 0 {
		return MCPSettings{}
	}
	out := MCPSettings{Servers: map[string]MCPServer{}}
	maps.Copy(out.Servers, org.Servers)
	for k, v := range repo.Servers {
		out.Servers[k] = v
		if out.repo == nil {
			out.repo = map[string]bool{}
		}
		out.repo[k] = true
	}
	return out
}

// LoginScope is the scope whose login the server called name signs in
// with, in a session of repo: the repository's when its entry is the
// repository's own (MergeMCP records it), else the organization's, whose
// one login serves every repository that inherits the entry.
func (s MCPSettings) LoginScope(name, repo string) string {
	if repo != "" && s.repo[name] {
		return store.RepoScope(repo)
	}
	return store.ScopeOrg
}

// MCPSkill is what settings/mcp asks of a skill to say which servers it
// may use (skills.Skill.MCPSkill builds it).
type MCPSkill struct {
	Name string
	// Named are the servers its front matter names (mcp:).
	Named []string
	// Factory says the skill comes from a repository's .factory directory.
	// Whoever can change that repository's default branch wrote it and
	// chose its name, and the resolver takes it before the organization's
	// skill of the same name.
	Factory bool
}

// MCPRefusal is a server a skill does not get because of the server's
// skills list.
type MCPRefusal struct {
	Server string
	// Factory says the list is the organization's and the skill comes
	// from a repository's .factory directory, which no name on that list
	// covers. Otherwise the list does not name the skill.
	Factory bool
}

// MCPNotCovered is why a skill from a repository's .factory directory does
// not get a server whose skills list is the organization's.
const MCPNotCovered = "its skills list in the organization's settings/mcp does not cover a skill from the repository's .factory"

// Reason says, in fixed words but for the skill's name, why the skill does
// not get the server.
func (r MCPRefusal) Reason(skill string) string {
	if r.Factory {
		return MCPNotCovered
	}
	return "its skills list in settings/mcp does not name " + skill
}

// ForSkill lists the servers a skill may use, sorted by name. A server's
// Skills list is a limit: a server with one goes to the skills it names, or
// to every skill with "*", and to no other, whatever a skill's front matter
// says. A server without one goes to the skills whose front matter names
// it.
//
// A name on the list of an organization's entry does not cover a skill
// from a repository's .factory directory: that name is the repository's to
// take, so the list would be no limit for whoever can change its default
// branch. Such a skill gets an organization's server with "*", or without a
// list when its front matter names it. An entry of the repository's own
// object, which an admin wrote for that repository, covers the
// repository's skills by name, .factory ones included.
func (s MCPSettings) ForSkill(sk MCPSkill) []NamedMCPServer {
	var out []NamedMCPServer
	for _, name := range s.sortedServerNames() {
		srv := s.Servers[name]
		if s.covers(name, sk) || len(srv.Skills) == 0 && slices.Contains(sk.Named, name) {
			out = append(out, NamedMCPServer{Name: name, MCPServer: srv})
		}
	}
	return out
}

// Refused lists, sorted by server, the servers a skill does not get
// because of their Skills list: those its front matter names whose list
// does not cover it, and those whose list holds its name without covering
// it (a skill from a repository's .factory and an organization's list).
func (s MCPSettings) Refused(sk MCPSkill) []MCPRefusal {
	var out []MCPRefusal
	for _, name := range s.sortedServerNames() {
		srv := s.Servers[name]
		if len(srv.Skills) == 0 || s.covers(name, sk) {
			continue
		}
		factory := sk.Factory && !s.repo[name]
		if slices.Contains(sk.Named, name) || factory && slices.Contains(srv.Skills, sk.Name) {
			out = append(out, MCPRefusal{Server: name, Factory: factory})
		}
	}
	return out
}

// covers reports whether the Skills list of the server called name gives
// the server to the skill.
func (s MCPSettings) covers(name string, sk MCPSkill) bool {
	list := s.Servers[name].Skills
	if slices.Contains(list, "*") {
		return true
	}
	if sk.Factory && !s.repo[name] {
		return false
	}
	return slices.Contains(list, sk.Name)
}

// TimeoutOrDefault is the bound of one call.
func (s MCPServer) TimeoutOrDefault() time.Duration {
	if s.Timeout == 0 {
		return DefaultMCPTimeout
	}
	return s.Timeout.D()
}

// MaxResult is the bound of one call's result, in bytes.
func (s MCPServer) MaxResult() int {
	if s.MaxResultBytes == 0 {
		return DefaultMCPMaxResult
	}
	return s.MaxResultBytes
}

// Allows reports whether the server offers the tool.
func (s MCPServer) Allows(tool string) bool {
	return slices.Contains(s.Tools, "*") || slices.Contains(s.Tools, tool)
}

// MCPWith is the MCP servers a repository's sessions see (the org's, for
// ""), with the given settings/mcp objects, by scope, in place of the
// active ones: what a config document that holds them leaves the scope
// with. With none it is what Snapshot(repo).MCP holds.
func (m *Manager) MCPWith(repo string, objects map[string]MCPSettings) MCPSettings {
	s, _ := m.mcpAt(repo, func(scope string) (MCPSettings, string) {
		if v, ok := objects[scope]; ok {
			return v, ""
		}
		var v MCPSettings
		id, _ := m.get(scope, ObjMCP, &v)
		return v, id
	})
	return s
}

// mcpAt builds the settings for repo from the org's and the repository's
// objects, as pick reads them (with the revision ID, empty when absent).
func (m *Manager) mcpAt(repo string, pick func(scope string) (MCPSettings, string)) (MCPSettings, map[string]string) {
	revs := map[string]string{}
	org, id := pick(store.ScopeOrg)
	if id != "" {
		revs[key(store.ScopeOrg, ObjMCP)] = id
	}
	if repo == "" {
		return org, revs
	}
	over, id := pick(store.RepoScope(repo))
	if id != "" {
		revs[key(store.RepoScope(repo), ObjMCP)] = id
	}
	return MergeMCP(org, over), revs
}
