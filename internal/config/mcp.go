package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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
}

// MCPServer is one server. Exactly one of URL (a remote server kōjō
// connects to) and Command (a local one, run in the session's sandbox) is set.
type MCPServer struct {
	URL string `json:"url,omitempty" yaml:"url,omitempty"`
	// Credential names an entry of kojo.yaml's credentials, whose header
	// kōjō adds to requests to URL. The day-2 object cannot see kojo.yaml,
	// so only the name's shape is checked here.
	Credential string   `json:"credential,omitempty" yaml:"credential,omitempty"`
	Command    []string `json:"command,omitempty" yaml:"command,omitempty"`
	// Env is the environment of a Command server.
	Env map[string]MCPEnv `json:"env,omitempty" yaml:"env,omitempty"`
	// Egress is hosts a Command server may reach.
	Egress []string `json:"egress,omitempty" yaml:"egress,omitempty"`
	// Tools lists the tool names offered, or "*". Required.
	Tools []string `json:"tools" yaml:"tools"`
	// Skills names the skills that may use the server, or "*", and no
	// other skill may. Without it, the server goes to the skills whose own
	// front matter names it.
	Skills []string `json:"skills,omitempty" yaml:"skills,omitempty"`
	// Timeout bounds one call (default 60s, at most 10m).
	Timeout Duration `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	// MaxResultBytes bounds a call's result (default 64 KiB, at most 1 MiB).
	MaxResultBytes int `json:"max_result_bytes,omitempty" yaml:"max_result_bytes,omitempty"`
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
	}
	return errors.Join(errs...)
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
			errs = append(errs, fmt.Errorf("url %q is not an http(s) URL", s.URL))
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
// replaces the org's server of that name whole.
func MergeMCP(org, repo MCPSettings) MCPSettings {
	if len(org.Servers)+len(repo.Servers) == 0 {
		return MCPSettings{}
	}
	out := MCPSettings{Servers: map[string]MCPServer{}}
	for _, m := range []map[string]MCPServer{org.Servers, repo.Servers} {
		for k, v := range m {
			out.Servers[k] = v
		}
	}
	return out
}

// ForSkill lists the servers a skill may use, sorted by name. A server's
// Skills list is a limit: a server with one goes to the skills it names, or
// to every skill with "*", and to no other, whatever a skill's front matter
// says. A server without one goes to the skills whose front matter names
// it (named).
func (s MCPSettings) ForSkill(skill string, named []string) []NamedMCPServer {
	var out []NamedMCPServer
	for _, name := range s.sortedServerNames() {
		srv := s.Servers[name]
		if srv.lists(skill) || len(srv.Skills) == 0 && slices.Contains(named, name) {
			out = append(out, NamedMCPServer{Name: name, MCPServer: srv})
		}
	}
	return out
}

// Refused lists, sorted, the servers a skill's front matter names (named)
// that it does not get: those whose Skills list does not name it.
func (s MCPSettings) Refused(skill string, named []string) []string {
	var out []string
	for _, name := range s.sortedServerNames() {
		if srv := s.Servers[name]; len(srv.Skills) > 0 && !srv.lists(skill) && slices.Contains(named, name) {
			out = append(out, name)
		}
	}
	return out
}

// lists reports whether the server's Skills names the skill, or every skill.
func (s MCPServer) lists(skill string) bool {
	return slices.Contains(s.Skills, skill) || slices.Contains(s.Skills, "*")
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
