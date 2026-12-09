package config

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/xavidop/kojo/internal/netguard"
)

// The types of a named credential (credentials.<name>.type): how what it
// holds reaches a request.
const (
	// CredentialHeader is a value sent in one header. It is the type of a
	// credential that names none.
	CredentialHeader = "header"
	// CredentialBasic is a username and password sent as
	// "Authorization: Basic …".
	CredentialBasic = "basic"
	// CredentialQuery is a key added to the request's query.
	CredentialQuery = "query"
	// CredentialClientCert is a PEM certificate and key presented in the
	// TLS handshake.
	CredentialClientCert = "client_cert"
	// CredentialAWS is a SigV4 signature from kōjō's default AWS
	// credential chain.
	CredentialAWS = "aws"
	// CredentialGoogle is an identity or access token from Google's
	// Application Default Credentials.
	CredentialGoogle = "google"
	// CredentialAzure is an Entra ID token from DefaultAzureCredential.
	CredentialAzure = "azure"
	// CredentialOAuthClient is an OAuth client ID and secret, which a
	// server's oauth block names as its client.
	CredentialOAuthClient = "oauth_client"
)

// credentialTypes are the types, in the order the docs list them.
var credentialTypes = []string{
	CredentialHeader, CredentialBasic, CredentialQuery, CredentialClientCert,
	CredentialAWS, CredentialGoogle, CredentialAzure, CredentialOAuthClient,
}

// credentialFields are the fields each type takes besides hosts, by their
// key in kojo.yaml.
var credentialFields = map[string][]string{
	CredentialHeader:      {"value", "header", "format"},
	CredentialBasic:       {"username", "value"},
	CredentialQuery:       {"param", "value"},
	CredentialClientCert:  {"cert_file", "key_file"},
	CredentialAWS:         {"region", "service", "role_arn"},
	CredentialGoogle:      {"audience", "scopes"},
	CredentialAzure:       {"scope"},
	CredentialOAuthClient: {"client_id", "value", "token_hosts"},
}

// NamedCredential is a secret, or a way to get one, that a kit, an agent
// engine or an MCP server names in `credentials`. kojo-proxy sets a header
// or basic credential on requests to the hosts the kit allows it for, so a
// sandbox only ever sees a placeholder. The other types are for url MCP
// servers.
type NamedCredential struct {
	// Type says what a request gets from the credential and which fields
	// it takes besides hosts: header (the default; value, header, format),
	// basic (username, value), query (param, value), client_cert
	// (cert_file, key_file), aws (region, service, role_arn), google
	// (audience or scopes), azure (scope) or oauth_client (client_id,
	// value, token_hosts). A field of another type is refused.
	Type string `yaml:"type,omitempty" json:"type,omitempty"`
	// Value is the secret: a header's value, usually
	// "${ANTHROPIC_API_KEY}", a basic password, a query key or an
	// oauth_client's client secret. At least 8 bytes: kōjō takes the value
	// out of what an MCP server answers, and a shorter one cannot be kept
	// out of a text. The other types have none.
	Value string `yaml:"value,omitempty" json:"value,omitempty"`
	// Header is the request header a header credential's value goes in.
	// Default "Authorization".
	Header string `yaml:"header,omitempty" json:"header,omitempty"`
	// Format is a printf format with one %s that turns a header
	// credential's value into the header's value. Default "Bearer %s";
	// "%s" sends the value as it is.
	Format string `yaml:"format,omitempty" json:"format,omitempty"`
	// Hosts are the only hosts what the credential yields may be sent to,
	// written as egress entries: a hostname or "*.domain" for ports 443
	// and 80, or either with ":port" for that port only. An engine, an MCP
	// server, a plugin or a kit that names the credential for another host
	// is refused. Required for every type but header; a header credential
	// without hosts goes to any host the day-2 objects name.
	Hosts []string `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	// Username is a basic credential's user. It may not hold a colon,
	// which ends the username in Basic auth.
	Username string `yaml:"username,omitempty" json:"username,omitempty"`
	// Param is the query parameter a query credential's value is sent in:
	// 1 to 64 letters, digits, "_", ".", "~" or "-".
	Param string `yaml:"param,omitempty" json:"param,omitempty"`
	// CertFile is the absolute path of a client_cert's PEM certificate.
	// Loading kojo.yaml does not read it.
	CertFile string `yaml:"cert_file,omitempty" json:"cert_file,omitempty"`
	// KeyFile is the absolute path of a client_cert's PEM private key.
	// Loading kojo.yaml does not read it.
	KeyFile string `yaml:"key_file,omitempty" json:"key_file,omitempty"`
	// Region is the AWS region an aws credential signs for, such as
	// "us-east-1".
	Region string `yaml:"region,omitempty" json:"region,omitempty"`
	// Service is the AWS service name an aws credential signs for, such as
	// "execute-api".
	Service string `yaml:"service,omitempty" json:"service,omitempty"`
	// RoleARN is an IAM role an aws credential assumes, from the default
	// credential chain's identity. Optional.
	RoleARN string `yaml:"role_arn,omitempty" json:"role_arn,omitempty"`
	// Audience makes a google credential an identity token for this
	// audience, such as a Cloud Run service's URL. Exactly one of audience
	// and scopes.
	Audience string `yaml:"audience,omitempty" json:"audience,omitempty"`
	// Scopes make a google credential an access token with these scopes.
	// Exactly one of audience and scopes.
	Scopes []string `yaml:"scopes,omitempty" json:"scopes,omitempty"`
	// Scope is the scope an azure credential's Entra ID token is for, such
	// as "api://<app>/.default".
	Scope string `yaml:"scope,omitempty" json:"scope,omitempty"`
	// ClientID is an oauth_client's client ID; Value is its secret.
	ClientID string `yaml:"client_id,omitempty" json:"client_id,omitempty"`
	// TokenHosts are the only hosts an oauth_client's secret may be sent
	// to (its token and revocation endpoints), written as hosts are.
	// Required for that type. Hosts are then the MCP servers its tokens
	// may go to.
	TokenHosts []string `yaml:"token_hosts,omitempty" json:"token_hosts,omitempty"`
}

// Kind is the credential's type: Type, or header when Type is empty.
func (c NamedCredential) Kind() string {
	if c.Type == "" {
		return CredentialHeader
	}
	return c.Type
}

// AsHeader reports whether the credential is sent as one header value,
// which a header and a basic credential are.
func (c NamedCredential) AsHeader() bool {
	k := c.Kind()
	return k == CredentialHeader || k == CredentialBasic
}

// AllowsTokenHost reports whether an oauth_client's secret may be sent to
// host, matched against TokenHosts as AllowsHost matches Hosts. As for
// every type but header, an empty list allows no host: without
// token_hosts the secret goes nowhere.
func (c NamedCredential) AllowsTokenHost(host string) bool {
	return HostAllowed(c.TokenHosts, host)
}

// Secrets lists the forms of the credential's secret that must never
// appear in a text kōjō shows or keeps: a header's value and its formatted
// value; a basic password, the base64 of "username:password" and the
// header's value; a query key raw and query-escaped; a client secret. The
// other types hold no secret in kojo.yaml.
func (c NamedCredential) Secrets() []string {
	if c.Value == "" {
		return nil
	}
	var out []string
	add := func(s string) {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	switch c.Kind() {
	case CredentialHeader:
		add(c.Value)
		add(c.HeaderValue())
	case CredentialBasic:
		add(c.Value)
		add(c.basicPair())
		add(c.HeaderValue())
	case CredentialQuery:
		add(c.Value)
		add(url.QueryEscape(c.Value))
	case CredentialOAuthClient:
		add(c.Value)
	}
	return out
}

// basicPair is the base64 of "username:password" that Basic auth sends.
func (c NamedCredential) basicPair() string {
	return base64.StdEncoding.EncodeToString([]byte(c.Username + ":" + c.Value))
}

// AllowsHost reports whether the credential may be sent to host, an egress
// entry (a hostname, or host:port for a port other than 443 and 80; see
// sandbox.EgressHost). A header credential without Hosts may go to any
// host; a credential of another type needs Hosts (validateCredentials) and
// without them goes nowhere; one with Hosts goes only to a host one of them
// covers, for the same port (HostAllowed). It is the one check every use of
// a named credential makes: internal/mcplogin's resolver, which the core
// and doctor's probes both ask. A host that holds a byte outside ASCII or a
// '%' is allowed for no credential, a header credential without Hosts
// included (netguard.ASCIIHost): net/http dials such a host by another name.
func (c NamedCredential) AllowsHost(host string) bool {
	if !netguard.ASCIIHost(host) {
		return false
	}
	if len(c.Hosts) == 0 {
		return c.Kind() == CredentialHeader
	}
	return HostAllowed(c.Hosts, host)
}

// HostsError is the error for a use of the credential called name on host,
// which its Hosts do not cover.
func (c NamedCredential) HostsError(name, host string) error {
	return fmt.Errorf("the credential %s may not be sent to %s: kojo.yaml lists the hosts it is for (credentials.%s.hosts)", name, host, name)
}

// MCPBoot is the `mcp` section of kojo.yaml: what the deployment allows
// MCP servers to reach.
type MCPBoot struct {
	// PrivateHosts are hosts an MCP server's URL may resolve to a private
	// address for (an MCP server on the cluster network). Names only, no
	// port.
	PrivateHosts []string `yaml:"private_hosts,omitempty" json:"private_hosts,omitempty"`
}

// HeaderName is the header the credential is set in: Header for a header
// credential (default "Authorization"), "Authorization" for a basic one.
func (c NamedCredential) HeaderName() string {
	if c.Header == "" || c.Kind() == CredentialBasic {
		return "Authorization"
	}
	return c.Header
}

// HeaderValue is the header's full value: the value through Format for a
// header credential, "Basic " and the base64 of "username:password" for a
// basic one. The other types are not sent in a header (AsHeader is false)
// and have none, so a caller that sets a header from one sends no secret.
func (c NamedCredential) HeaderValue() string {
	switch c.Kind() {
	case CredentialHeader:
		f := c.Format
		if f == "" {
			f = "Bearer %s"
		}
		return fmt.Sprintf(f, c.Value)
	case CredentialBasic:
		return "Basic " + c.basicPair()
	}
	return ""
}

// minCredentialBytes is the shortest value a named credential may have. The
// value is taken out, as text, of what an MCP server that was given it
// answers (redact in internal/core/mcptools.go): one of a few bytes would
// take ordinary text out of every answer, and is no secret either.
const minCredentialBytes = 8

var (
	credentialNameRE = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	headerTokenRE    = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
	queryParamRE     = regexp.MustCompile(`^[A-Za-z0-9_.~-]{1,64}$`)
	credRegionRE     = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	credServiceRE    = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
	// roleARNRE is an IAM role's ARN in any partition (aws, aws-cn,
	// aws-us-gov, ...): a 12-digit account and a role name, with its path.
	roleARNRE = regexp.MustCompile(`^arn:aws(-[a-z]+)*:iam::[0-9]{12}:role/[!-~]+$`)
)

// setFields are the keys of the fields c sets, besides hosts, in the order
// the struct has them.
func (c NamedCredential) setFields() []string {
	var out []string
	for _, f := range []struct {
		key string
		set bool
	}{
		{"value", c.Value != ""},
		{"header", c.Header != ""},
		{"format", c.Format != ""},
		{"username", c.Username != ""},
		{"param", c.Param != ""},
		{"cert_file", c.CertFile != ""},
		{"key_file", c.KeyFile != ""},
		{"region", c.Region != ""},
		{"service", c.Service != ""},
		{"role_arn", c.RoleARN != ""},
		{"audience", c.Audience != ""},
		{"scopes", len(c.Scopes) > 0},
		{"scope", c.Scope != ""},
		{"client_id", c.ClientID != ""},
		{"token_hosts", len(c.TokenHosts) > 0},
	} {
		if f.set {
			out = append(out, f.key)
		}
	}
	return out
}

// hasControl reports whether s holds a control character.
func hasControl(s string) bool { return strings.IndexFunc(s, unicode.IsControl) >= 0 }

// oneWord reports whether s is not empty and holds no white space and no
// control character: one scope, one audience.
func oneWord(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

func (b *Boot) validateCredentials() []error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	forges := map[string]bool{}
	for _, n := range b.ForgeNames() {
		forges[n] = true
	}
	for _, name := range b.CredentialNames() {
		c := b.Credentials[name]
		if !credentialNameRE.MatchString(name) {
			bad("credentials: name %q must match [a-z0-9-], 1 to 40 characters", name)
		}
		if forges[name] {
			bad("credentials.%s: the name belongs to the configured forge of that name", name)
		}
		kind := c.Kind()
		fields, known := credentialFields[kind]
		if !known {
			bad("credentials.%s.type %q is not a credential type: one of %s", name, c.Type, strings.Join(credentialTypes, ", "))
			continue
		}
		for _, f := range c.setFields() {
			if !slices.Contains(fields, f) {
				bad("credentials.%s.%s does not apply to type %s, which takes %s", name, f, kind, strings.Join(fields, ", "))
			}
		}
		if kind != CredentialHeader && len(c.Hosts) == 0 {
			bad("credentials.%s.hosts is required for type %s: it lists the only hosts what the credential yields may be sent to", name, kind)
		}
		for _, h := range c.Hosts {
			if err := ValidHostPattern(h); err != nil {
				bad("credentials.%s.hosts: %v", name, err)
			}
		}
		if slices.Contains(fields, "value") {
			switch {
			case strings.TrimSpace(c.Value) == "":
				bad("credentials.%s.value is empty", name)
			case len(c.Value) < minCredentialBytes:
				// The value itself is not quoted.
				bad("credentials.%s.value is %d bytes: a credential shorter than %d bytes cannot be kept out of what a server answers", name, len(c.Value), minCredentialBytes)
			}
			if hasControl(c.Value) {
				bad("credentials.%s.value contains a control character", name)
			}
		}
		switch kind {
		case CredentialHeader:
			if c.Header != "" && !headerTokenRE.MatchString(c.Header) {
				bad("credentials.%s.header %q is not a valid header name", name, c.Header)
			}
			if c.Format != "" && (strings.Count(c.Format, "%s") != 1 || strings.Count(c.Format, "%") != 1) {
				bad("credentials.%s.format %q needs exactly one %%s and no other %%", name, c.Format)
			}
		case CredentialBasic:
			switch {
			case strings.TrimSpace(c.Username) == "":
				bad("credentials.%s.username is required for type basic", name)
			case strings.Contains(c.Username, ":"):
				bad("credentials.%s.username contains a colon, which ends the username in Basic auth", name)
			case hasControl(c.Username):
				bad("credentials.%s.username contains a control character", name)
			}
		case CredentialQuery:
			switch {
			case c.Param == "":
				bad("credentials.%s.param is required for type query", name)
			case !queryParamRE.MatchString(c.Param):
				bad("credentials.%s.param %q must be 1 to 64 letters, digits, _, ., ~ or -", name, c.Param)
			}
		case CredentialClientCert:
			// The files are not read here: they may be mounted after kōjō
			// starts, and they change when they are rotated.
			for _, f := range []struct{ key, path string }{{"cert_file", c.CertFile}, {"key_file", c.KeyFile}} {
				switch {
				case f.path == "":
					bad("credentials.%s.%s is required for type client_cert", name, f.key)
				case !filepath.IsAbs(f.path):
					bad("credentials.%s.%s %q is not an absolute path", name, f.key, f.path)
				}
			}
		case CredentialAWS:
			switch {
			case c.Region == "":
				bad("credentials.%s.region is required for type aws", name)
			case !credRegionRE.MatchString(c.Region):
				bad("credentials.%s.region %q must be 1 to 32 lowercase letters, digits or -", name, c.Region)
			}
			switch {
			case c.Service == "":
				bad("credentials.%s.service is required for type aws", name)
			case !credServiceRE.MatchString(c.Service):
				bad("credentials.%s.service %q must be 1 to 64 lowercase letters, digits or -", name, c.Service)
			}
			if c.RoleARN != "" && !roleARNRE.MatchString(c.RoleARN) {
				bad("credentials.%s.role_arn %q is not an IAM role's ARN (arn:aws:iam::<12-digit account>:role/<name>)", name, c.RoleARN)
			}
		case CredentialGoogle:
			switch {
			case c.Audience != "" && len(c.Scopes) > 0:
				bad("credentials.%s.audience and credentials.%s.scopes exclude each other: an audience gets an identity token, scopes an access token", name, name)
			case c.Audience == "" && len(c.Scopes) == 0:
				bad("credentials.%s.audience or credentials.%s.scopes is required for type google: an audience gets an identity token, scopes an access token", name, name)
			}
			if c.Audience != "" && !oneWord(c.Audience) {
				bad("credentials.%s.audience contains white space or a control character", name)
			}
			for i, s := range c.Scopes {
				if !oneWord(s) {
					bad("credentials.%s.scopes[%d] is empty or contains white space or a control character: list each scope on its own", name, i)
				}
			}
		case CredentialAzure:
			switch {
			case c.Scope == "":
				bad("credentials.%s.scope is required for type azure", name)
			case !oneWord(c.Scope):
				bad("credentials.%s.scope contains white space or a control character: it is one scope", name)
			}
		case CredentialOAuthClient:
			switch {
			case strings.TrimSpace(c.ClientID) == "":
				bad("credentials.%s.client_id is required for type oauth_client", name)
			case hasControl(c.ClientID):
				bad("credentials.%s.client_id contains a control character", name)
			}
			if len(c.TokenHosts) == 0 {
				bad("credentials.%s.token_hosts is required for type oauth_client: it lists the only hosts the client secret may be sent to (the token and revocation endpoints)", name)
			}
			for _, h := range c.TokenHosts {
				if err := ValidHostPattern(h); err != nil {
					bad("credentials.%s.token_hosts: %v", name, err)
				}
			}
		}
	}
	for _, h := range b.MCP.PrivateHosts {
		if err := ValidHostPattern(h); err != nil {
			bad("mcp.private_hosts: %v", err)
		} else if _, _, hasPort := SplitHostPattern(h); hasPort {
			bad("mcp.private_hosts: %q: name the host without a port", h)
		}
	}
	return errs
}

// CredentialNames lists the named credentials, sorted.
func (b *Boot) CredentialNames() []string {
	out := make([]string, 0, len(b.Credentials))
	for n := range b.Credentials {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// CredentialInfo is what may be shown of a named credential: its name, its
// type and the hosts it is for, never what it holds.
type CredentialInfo struct {
	Name  string   `json:"name"`
	Type  string   `json:"type"`
	Hosts []string `json:"hosts"`
}

// CredentialList lists the named credentials by name, for an admin who
// names one in settings/mcp. A credential without hosts has an empty list.
func (b *Boot) CredentialList() []CredentialInfo {
	out := make([]CredentialInfo, 0, len(b.Credentials))
	for _, n := range b.CredentialNames() {
		c := b.Credentials[n]
		out = append(out, CredentialInfo{Name: n, Type: c.Kind(), Hosts: append([]string{}, c.Hosts...)})
	}
	return out
}
