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
	// Value is the secret, usually "${ANTHROPIC_API_KEY}".
	Value string `yaml:"value" json:"value" jsonschema:"required"`
	// Header is the request header the value goes in. Default
	// "Authorization".
	Header string `yaml:"header,omitempty" json:"header,omitempty"`
	// Format is a printf format with one %s that turns the value into the
	// header's value. Default "Bearer %s"; "%s" sends the value as it is.
	Format string `yaml:"format,omitempty" json:"format,omitempty"`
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
		if strings.TrimSpace(c.Value) == "" {
			bad("credentials.%s.value is empty", name)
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
