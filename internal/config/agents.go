package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/store"
)

// ObjAgents is AgentSettings: which engine runs each skill, and how each
// coding-agent CLI is set up. A repository's object overrides the org's key
// by key, each skills entry and each engine replaced whole.
const ObjAgents = "settings/agents"

// EngineKojo is kōjō's own subagent loop, the default engine. It needs no
// entry in AgentSettings.Engines.
const EngineKojo = "kojo"

// CLIEngines are the coding-agent CLIs an engine entry may configure.
var CLIEngines = []string{"claude-code", "codex", "grok", "agy"}

// MinEngineTimeout is the shortest EngineConfig.Timeout, and
// DefaultEngineTimeout the one of an engine that sets none.
const (
	MinEngineTimeout     = time.Minute
	DefaultEngineTimeout = 30 * time.Minute
)

// AgentSettings says which engine runs a skill and how each CLI engine is
// set up.
type AgentSettings struct {
	// Default is the engine of skills not listed in Skills. Empty means kojo.
	Default string `json:"default,omitempty" yaml:"default,omitempty"`
	// Skills maps a skill name to the engine that runs it.
	Skills map[string]string `json:"skills,omitempty" yaml:"skills,omitempty"`
	// Engines holds the setup of each CLI engine, by engine name.
	Engines map[string]EngineConfig `json:"engines,omitempty" yaml:"engines,omitempty"`
}

// EngineConfig is the setup of one CLI engine.
type EngineConfig struct {
	// Credential names an entry of kojo.yaml's credentials, or a forge. The
	// day-2 object cannot see kojo.yaml, so whether the name resolves is
	// checked where the engine is used and by doctor.
	Credential string `json:"credential,omitempty" yaml:"credential,omitempty"`
	Model      string `json:"model,omitempty" yaml:"model,omitempty"`
	// BaseURL replaces the provider's API host, for a gateway.
	BaseURL string `json:"base_url,omitempty" yaml:"base_url,omitempty"`
	// Version pins the CLI; kōjō installs it when the image lacks it.
	Version string `json:"version,omitempty" yaml:"version,omitempty"`
	// Price is what the model costs; every turn is priced with it.
	Price *EnginePrice `json:"price,omitempty" yaml:"price,omitempty"`
	// Timeout bounds one run (default 30m, at least 1m).
	Timeout Duration `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	// Web lets the CLI use the provider's own web search and fetch tools.
	Web bool `json:"web,omitempty" yaml:"web,omitempty"`
	// Egress is hosts a run may reach beyond the kit's.
	Egress  []string      `json:"egress,omitempty" yaml:"egress,omitempty"`
	Plugins []AgentPlugin `json:"plugins,omitempty" yaml:"plugins,omitempty"`
	// RepositoryPlugins lets the CLI load the repository's own plugin
	// configuration. It applies in a repository's object only; the core
	// ignores it in the org's.
	RepositoryPlugins bool `json:"repository_plugins,omitempty" yaml:"repository_plugins,omitempty"`
	// Args are flags added to the CLI's command.
	Args []string `json:"args,omitempty" yaml:"args,omitempty"`
}

// EnginePrice is what an engine's model costs, in USD per million tokens. It
// has a rate a model tier's Price lacks: a CLI reports the tokens its
// provider read from its cache apart from the rest of the input, and
// providers charge less for them. All three rates are written in an object:
// one left out is refused by name, because a rate nobody wrote is 0 and
// tokens priced at 0 are tokens no budget or limit counts. 0 itself is
// allowed, written out (kojo doctor warns about it).
type EnginePrice struct {
	InputPerMTok  float64 `json:"input_per_mtok" yaml:"input_per_mtok"`
	OutputPerMTok float64 `json:"output_per_mtok" yaml:"output_per_mtok"`
	// CachedInputPerMTok prices the input tokens the provider read from its
	// cache.
	CachedInputPerMTok float64 `json:"cached_input_per_mtok" yaml:"cached_input_per_mtok"`

	// missing names the rates a decoded object did not write, for
	// validation. A price built in Go has none: its zero rates are written
	// when it is marshalled.
	missing []string
}

// UnmarshalJSON decodes a price and notes which rates the object left out
// (or wrote as null), so validation can refuse them by name: decoded into
// the struct alone, a missing rate and a rate of 0 look the same. Unknown
// keys are refused here, since the object's strict decoding does not reach
// into a type with a decoder of its own.
func (p *EnginePrice) UnmarshalJSON(b []byte) error {
	var raw struct {
		Input  *float64 `json:"input_per_mtok"`
		Output *float64 `json:"output_per_mtok"`
		Cached *float64 `json:"cached_input_per_mtok"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	*p = EnginePrice{}
	for _, r := range []struct {
		key string
		src *float64
		dst *float64
	}{
		{"input_per_mtok", raw.Input, &p.InputPerMTok},
		{"output_per_mtok", raw.Output, &p.OutputPerMTok},
		{"cached_input_per_mtok", raw.Cached, &p.CachedInputPerMTok},
	} {
		if r.src == nil {
			p.missing = append(p.missing, r.key)
			continue
		}
		*r.dst = *r.src
	}
	return nil
}

// Cost prices one turn: its input and output tokens, and the input tokens
// read from the provider's cache, which are not part of tokensIn. Without a
// price it is 0.
func (p *EnginePrice) Cost(tokensIn, tokensOut, tokensCached int64) float64 {
	if p == nil {
		return 0
	}
	return (float64(tokensIn)*p.InputPerMTok + float64(tokensOut)*p.OutputPerMTok + float64(tokensCached)*p.CachedInputPerMTok) / 1e6
}

// CheckBaseURL refuses a base_url that is not https outside dev mode: the
// CLI's requests to it carry the engine's key, which kojo-proxy sets on a
// plain http request as on any other. The object's own validation cannot
// see kojo.yaml's dev, so the API checks it when the object is written, the
// core before a run, and doctor.
func (e EngineConfig) CheckBaseURL(dev bool) error {
	if e.BaseURL == "" || dev {
		return nil
	}
	if u, err := url.Parse(e.BaseURL); err != nil || u.Scheme != "https" {
		return errors.New("base_url must use https: requests to it carry the engine's key (http is accepted in dev mode only)")
	}
	return nil
}

// RunTimeout is the engine's timeout, or DefaultEngineTimeout. The core
// caps it further at the sandbox's lifetime.
func (e EngineConfig) RunTimeout() time.Duration {
	if e.Timeout == 0 {
		return DefaultEngineTimeout
	}
	return e.Timeout.D()
}

// AgentPlugin is a plugin installed for a CLI run, pinned to a commit.
type AgentPlugin struct {
	Name       string `json:"name" yaml:"name"`
	Source     string `json:"source" yaml:"source"`
	Ref        string `json:"ref" yaml:"ref"`
	Path       string `json:"path,omitempty" yaml:"path,omitempty"`
	Credential string `json:"credential,omitempty" yaml:"credential,omitempty"`
}

var (
	fullSHA        = regexp.MustCompile(`^[0-9a-f]{40}$`)
	pluginName     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	githubName     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	cliVersionText = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
)

// validEngineName reports whether name is kojo or one of CLIEngines.
func validEngineName(name string) bool {
	return name == EngineKojo || slices.Contains(CLIEngines, name)
}

// CheckEngineChoice checks the engine a request names: empty (the
// configured one), kojo, or one of CLIEngines. Whether the engine is
// configured is decided when the skill runs.
func CheckEngineChoice(name string) error {
	if name == "" || validEngineName(name) {
		return nil
	}
	return fmt.Errorf("engine %q is not an engine (one of %s)", name, strings.Join(append([]string{EngineKojo}, CLIEngines...), ", "))
}

// Validate checks engine names, and every engine's setup, skills and
// engines in name order.
func (a AgentSettings) Validate() error {
	var errs []error
	list := strings.Join(append([]string{EngineKojo}, CLIEngines...), ", ")
	if a.Default != "" && !validEngineName(a.Default) {
		errs = append(errs, fmt.Errorf("default: %q is not an engine (one of %s)", a.Default, list))
	}
	for _, skill := range slices.Sorted(maps.Keys(a.Skills)) {
		engine := a.Skills[skill]
		if !SkillNameRE.MatchString(skill) {
			errs = append(errs, fmt.Errorf("skills: %q is not a skill name (lower case letters, digits and -)", skill))
		}
		if !validEngineName(engine) {
			errs = append(errs, fmt.Errorf("skills.%s: %q is not an engine (one of %s)", skill, engine, list))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(a.Engines)) {
		e := a.Engines[name]
		if !slices.Contains(CLIEngines, name) {
			errs = append(errs, fmt.Errorf("engines: %q is not a configurable engine (one of %s); %s needs no entry", name, strings.Join(CLIEngines, ", "), EngineKojo))
			continue
		}
		if err := e.validate(); err != nil {
			errs = append(errs, fmt.Errorf("engines.%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func (e EngineConfig) validate() error {
	var errs []error
	if e.Credential == "" {
		errs = append(errs, errors.New("credential is required"))
	}
	if e.Model == "" {
		errs = append(errs, errors.New("model is required"))
	}
	if e.BaseURL != "" {
		if u, err := url.Parse(e.BaseURL); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			errs = append(errs, fmt.Errorf("base_url %q is not an http(s) URL", e.BaseURL))
		} else if err := asciiURLHost(e.BaseURL); err != nil {
			errs = append(errs, fmt.Errorf("base_url: %w", err))
		}
	}
	if e.Version != "" && !cliVersionText.MatchString(e.Version) {
		errs = append(errs, fmt.Errorf("version %q is not a version number", e.Version))
	}
	if e.Price == nil {
		errs = append(errs, errors.New("price is required: a CLI's turns are priced with it, and budgets and limits count that cost"))
	} else {
		for _, key := range e.Price.missing {
			errs = append(errs, fmt.Errorf("price.%s is required: write the rate in USD per million tokens (0 is allowed, and the tokens it prices then cost nothing and no budget or limit counts them)", key))
		}
		if e.Price.InputPerMTok < 0 || e.Price.OutputPerMTok < 0 || e.Price.CachedInputPerMTok < 0 {
			errs = append(errs, errors.New("price cannot be negative"))
		}
	}
	if e.Timeout != 0 && e.Timeout.D() < MinEngineTimeout {
		errs = append(errs, fmt.Errorf("timeout %s is under %s", e.Timeout.D(), MinEngineTimeout))
	}
	for _, h := range e.Egress {
		if err := ValidHostPattern(h); err != nil {
			errs = append(errs, fmt.Errorf("egress: %w", err))
		}
	}
	for i, p := range e.Plugins {
		if err := p.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("plugins[%d]: %w", i, err))
		}
		// Each plugin has a directory of its own, named after it; a case-
		// insensitive file system would give two names that differ only in
		// case the same one.
		for _, q := range e.Plugins[:i] {
			if strings.EqualFold(p.Name, q.Name) {
				errs = append(errs, fmt.Errorf("plugins[%d]: the name %q is taken by another plugin", i, p.Name))
				break
			}
		}
	}
	for i, arg := range e.Args {
		if arg == "" {
			errs = append(errs, fmt.Errorf("args[%d] is empty", i))
		}
	}
	return errors.Join(errs...)
}

// Validate checks one plugin: its name is one path segment (it names the
// plugin's directory), its source a GitHub repository or an https URL
// with no user or password in it (a private repository's host gets the
// plugin's credential instead), its ref a full commit SHA, and its path
// stays inside the source. The core checks it again before a fetch.
func (p AgentPlugin) Validate() error {
	var errs []error
	if !pluginName.MatchString(p.Name) {
		errs = append(errs, fmt.Errorf("name %q is not a plugin name (letters, digits, dots, dashes and underscores, starting with a letter or digit)", p.Name))
	}
	if err := asciiURLHost(p.Source); err != nil {
		errs = append(errs, fmt.Errorf("source: %w", err))
	} else if !validPluginSource(p.Source) {
		errs = append(errs, fmt.Errorf("source %q is neither github.com/<owner>/<repo> nor an https:// URL with a host and no user or password", p.Source))
	}
	if !fullSHA.MatchString(p.Ref) {
		errs = append(errs, fmt.Errorf("ref %q is not a full 40-character commit SHA", p.Ref))
	}
	if p.Path != "" {
		if path.IsAbs(p.Path) || strings.HasPrefix(p.Path, "\\") || slices.Contains(strings.FieldsFunc(p.Path, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
			errs = append(errs, fmt.Errorf("path %q must be relative and stay inside the source", p.Path))
		}
	}
	return errors.Join(errs...)
}

func validPluginSource(s string) bool {
	if rest, ok := strings.CutPrefix(s, "github.com/"); ok {
		parts := strings.Split(rest, "/")
		return len(parts) == 2 && githubName.MatchString(parts[0]) && githubName.MatchString(parts[1])
	}
	if strings.HasPrefix(s, "https://") {
		u, err := url.Parse(s)
		return err == nil && u.Hostname() != "" && u.User == nil && !strings.Contains(u.Host, "*") &&
			ValidHostPattern(sandbox.EgressHost(u)) == nil
	}
	return false
}

// MergeAgents lays a repository's object over the org's: its default wins
// when set; skills and engines are merged entry by entry, each entry
// replaced whole. repository_plugins counts only in the repository's own
// object: the org's engine entries lose it, so turning it on for every
// repository at once is not possible.
func MergeAgents(org, repo AgentSettings) AgentSettings {
	out := AgentSettings{Default: org.Default}
	if repo.Default != "" {
		out.Default = repo.Default
	}
	if len(org.Skills)+len(repo.Skills) > 0 {
		out.Skills = map[string]string{}
		for _, m := range []map[string]string{org.Skills, repo.Skills} {
			for k, v := range m {
				out.Skills[k] = v
			}
		}
	}
	if len(org.Engines)+len(repo.Engines) > 0 {
		out.Engines = map[string]EngineConfig{}
		for k, v := range org.Engines {
			v.RepositoryPlugins = false
			out.Engines[k] = v
		}
		for k, v := range repo.Engines {
			out.Engines[k] = v
		}
	}
	return out
}

// EngineFor is the engine a skill runs on: its entry in Skills, else
// Default, else kojo. It does not check that the engine is configured.
func (a AgentSettings) EngineFor(skill string) string {
	if e := a.Skills[skill]; e != "" {
		return e
	}
	if a.Default != "" {
		return a.Default
	}
	return EngineKojo
}

// Engine returns the setup of a CLI engine.
func (a AgentSettings) Engine(name string) (EngineConfig, bool) {
	e, ok := a.Engines[name]
	return e, ok
}

// agentsAt builds the settings for repo from the org's and the repository's
// objects, as pick reads them (with the revision ID, empty when absent).
func (m *Manager) agentsAt(repo string, pick func(scope string) (AgentSettings, string)) (AgentSettings, map[string]string) {
	revs := map[string]string{}
	org, id := pick(store.ScopeOrg)
	if id != "" {
		revs[key(store.ScopeOrg, ObjAgents)] = id
	}
	if repo == "" {
		return MergeAgents(org, AgentSettings{}), revs
	}
	over, id := pick(store.RepoScope(repo))
	if id != "" {
		revs[key(store.RepoScope(repo), ObjAgents)] = id
	}
	return MergeAgents(org, over), revs
}
