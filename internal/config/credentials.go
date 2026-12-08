package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// NamedCredential is an API key a kit or an agent engine names in
// `credentials`. kojo-proxy sets it on requests to the hosts the kit
// allows it for; a sandbox only ever sees a placeholder.
type NamedCredential struct {
	// Value is the secret, usually "${ANTHROPIC_API_KEY}". At least 8
	// bytes: kōjō takes the value out of what an MCP server answers, and a
	// shorter one cannot be kept out of a text.
	Value string `yaml:"value" json:"value" jsonschema:"required"`
	// Header is the request header the value goes in. Default
	// "Authorization".
	Header string `yaml:"header,omitempty" json:"header,omitempty"`
	// Format is a printf format with one %s that turns the value into the
	// header's value. Default "Bearer %s"; "%s" sends the value as it is.
	Format string `yaml:"format,omitempty" json:"format,omitempty"`
	// Hosts are the only hosts the credential may be sent to, written as
	// egress entries: a hostname or "*.domain" for ports 443 and 80, or
	// either with ":port" for that port only. An engine, an MCP server, a
	// plugin or a kit that names the credential for another host is
	// refused. Empty means any host the day-2 objects name.
	Hosts []string `yaml:"hosts,omitempty" json:"hosts,omitempty"`
}

// AllowsHost reports whether the credential may be sent to host, an egress
// entry (a hostname, or host:port for a port other than 443 and 80; see
// sandbox.EgressHost). A credential without Hosts may go to any host; one
// with Hosts only to a host one of them covers, for the same port
// (HostAllowed). It is the one check every use of a named credential makes:
// the core where it resolves a name for a host (namedCredential) and
// doctor's probes.
func (c NamedCredential) AllowsHost(host string) bool {
	return len(c.Hosts) == 0 || HostAllowed(c.Hosts, host)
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

// HeaderName is the header the credential is set in.
func (c NamedCredential) HeaderName() string {
	if c.Header == "" {
		return "Authorization"
	}
	return c.Header
}

// HeaderValue is the header's full value.
func (c NamedCredential) HeaderValue() string {
	f := c.Format
	if f == "" {
		f = "Bearer %s"
	}
	return fmt.Sprintf(f, c.Value)
}

// minCredentialBytes is the shortest value a named credential may have. The
// value is taken out, as text, of what an MCP server that was given it
// answers (redact in internal/core/mcptools.go): one of a few bytes would
// take ordinary text out of every answer, and is no secret either.
const minCredentialBytes = 8

var (
	credentialNameRE = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	headerTokenRE    = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
)

func (b *Boot) validateCredentials() []error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	forges := map[string]bool{}
	for _, n := range b.ForgeNames() {
		forges[n] = true
	}
	for name, c := range b.Credentials {
		if !credentialNameRE.MatchString(name) {
			bad("credentials: name %q must match [a-z0-9-], 1 to 40 characters", name)
		}
		if forges[name] {
			bad("credentials.%s: the name belongs to the configured forge of that name", name)
		}
		switch {
		case strings.TrimSpace(c.Value) == "":
			bad("credentials.%s.value is empty", name)
		case len(c.Value) < minCredentialBytes:
			// The value itself is not quoted.
			bad("credentials.%s.value is %d bytes: a credential shorter than %d bytes cannot be kept out of what a server answers", name, len(c.Value), minCredentialBytes)
		}
		if strings.IndexFunc(c.Value, unicode.IsControl) >= 0 {
			bad("credentials.%s.value contains a control character, which would inject a header", name)
		}
		if c.Header != "" && !headerTokenRE.MatchString(c.Header) {
			bad("credentials.%s.header %q is not a valid header name", name, c.Header)
		}
		if c.Format != "" && (strings.Count(c.Format, "%s") != 1 || strings.Count(c.Format, "%") != 1) {
			bad("credentials.%s.format %q needs exactly one %%s and no other %%", name, c.Format)
		}
		for _, h := range c.Hosts {
			if err := ValidHostPattern(h); err != nil {
				bad("credentials.%s.hosts: %v", name, err)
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
