// Package compose_test reads the development stack's compose files and its
// kojo.yaml and checks what keeps a sandbox inside on the docker driver: the
// sandbox network has no way out and no address of the host, kojo-proxy is
// the only service on it, and the proxy's admin API does not listen there.
// It also checks the secrets key of the stack and of the single-VM install:
// both kojo.yaml files name it, scripts/dev-sbx.sh keeps the stack's across
// starts without printing it, and kojo-proxy gets a placeholder instead.
package compose_test

import (
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/secrets"
)

// composeFiles are the stack as scripts/dev-sbx.sh runs it:
// docker-compose.yml with docker-compose.dev.yml over it.
var composeFiles = []string{
	"../../deploy/compose/docker-compose.yml",
	"../../deploy/compose/docker-compose.dev.yml",
}

const (
	configFile = "../../deploy/compose/kojo.dev.yaml"
	proxy      = "kojo-proxy"
)

type network struct {
	Name       string            `yaml:"name"`
	Internal   bool              `yaml:"internal"`
	DriverOpts map[string]string `yaml:"driver_opts"`
}

type compose struct {
	Services map[string]struct {
		ContainerName string    `yaml:"container_name"`
		Networks      yaml.Node `yaml:"networks"`
	} `yaml:"services"`
	Networks map[string]network `yaml:"networks"`
}

// stack is what the compose files make together.
type stack struct {
	// services maps a service to the networks it is attached to, and those
	// to the aliases it has there.
	services map[string]map[string][]string
	// containerNames are the services' container_name.
	containerNames map[string]string
	networks       map[string]network
}

type devConfig struct {
	Sandbox struct {
		Docker struct {
			Network string `yaml:"network"`
		} `yaml:"docker"`
		Proxy struct {
			AdminListen  string   `yaml:"admin_listen"`
			AdminURL     string   `yaml:"admin_url"`
			AllowPrivate bool     `yaml:"allow_private"`
			PrivateHosts []string `yaml:"private_hosts"`
		} `yaml:"proxy"`
	} `yaml:"sandbox"`
	Forges struct {
		Forgejo struct {
			BaseURL string `yaml:"base_url"`
		} `yaml:"forgejo"`
	} `yaml:"forges"`
}

func load(t *testing.T) (stack, devConfig) {
	t.Helper()
	st := stack{services: map[string]map[string][]string{}, containerNames: map[string]string{}, networks: map[string]network{}}
	for _, file := range composeFiles {
		b, err := os.ReadFile(file)
		require.NoError(t, err)
		var c compose
		require.NoError(t, yaml.Unmarshal(b, &c), file)
		for name, s := range c.Services {
			if st.services[name] == nil {
				st.services[name] = map[string][]string{}
			}
			maps.Copy(st.services[name], attachments(t, s.Networks))
			if s.ContainerName != "" {
				st.containerNames[name] = s.ContainerName
			}
		}
		maps.Copy(st.networks, c.Networks)
	}
	for _, nets := range st.services {
		if len(nets) == 0 {
			nets["default"] = nil
		}
	}
	b, err := os.ReadFile(configFile)
	require.NoError(t, err)
	var cfg devConfig
	require.NoError(t, yaml.Unmarshal(b, &cfg), configFile)
	return st, cfg
}

// attachments returns the networks a service's `networks` key names, and
// the aliases it gives the service on each. Both forms of the key, a list
// and a map, are read.
func attachments(t *testing.T, n yaml.Node) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	switch n.Kind {
	case 0: // no networks key
	case yaml.SequenceNode:
		for _, item := range n.Content {
			out[item.Value] = nil
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			var v struct {
				Aliases []string `yaml:"aliases"`
			}
			require.NoError(t, n.Content[i+1].Decode(&v))
			out[n.Content[i].Value] = v.Aliases
		}
	default:
		t.Fatalf("networks: unexpected YAML node kind %d", n.Kind)
	}
	return out
}

// sandboxNetwork returns the compose key of the network the docker driver
// attaches sandboxes to.
func sandboxNetwork(t *testing.T, st stack, cfg devConfig) string {
	t.Helper()
	require.NotEmpty(t, cfg.Sandbox.Docker.Network, "kojo.dev.yaml names sandbox.docker.network")
	for key, n := range st.networks {
		if n.Name == cfg.Sandbox.Docker.Network {
			return key
		}
	}
	t.Fatalf("no compose network is named %q", cfg.Sandbox.Docker.Network)
	return ""
}

// The sandbox network has no route out, and the host has no address on it:
// Docker gives an internal network's bridge a gateway on the host unless
// told not to, and at that address a sandbox reaches every service the host
// serves on all interfaces, past the proxy.
func TestSandboxNetworkIsClosed(t *testing.T) {
	st, cfg := load(t)
	n := st.networks[sandboxNetwork(t, st, cfg)]
	assert.True(t, n.Internal, "the sandbox network is internal")
	assert.Equal(t, "true", n.DriverOpts["com.docker.network.bridge.inhibit_ipv4"], "the host has no address on the sandbox network")
}

// Nothing but kojo-proxy shares a network with the sandboxes: a sandbox
// reaches every port of whatever does.
func TestOnlyTheProxyIsOnTheSandboxNetwork(t *testing.T) {
	st, cfg := load(t)
	key := sandboxNetwork(t, st, cfg)
	var on []string
	for name, nets := range st.services {
		if _, ok := nets[key]; ok {
			on = append(on, name)
		}
	}
	assert.Equal(t, []string{proxy}, on)
}

var interpolated = regexp.MustCompile(`^\$\{[A-Z0-9_]+:-(.*)\}$`)

// The proxy's admin API changes any sandbox's allowlist, and its token is
// in dev.env for anyone to read. It must not listen on the sandbox network:
// admin_listen names an alias the proxy has on another network only, never
// a wildcard address, the service name or the container name (those resolve
// on every network the proxy is on), and the server uses the same name.
func TestProxyAdminIsOffTheSandboxNetwork(t *testing.T) {
	st, cfg := load(t)
	key := sandboxNetwork(t, st, cfg)
	nets, ok := st.services[proxy]
	require.True(t, ok, "the stack has a %s service", proxy)

	host, port, err := net.SplitHostPort(cfg.Sandbox.Proxy.AdminListen)
	require.NoError(t, err, "admin_listen %q", cfg.Sandbox.Proxy.AdminListen)
	require.NotEmpty(t, port)
	require.NotEmpty(t, host, "admin_listen without a host listens on every network, the sandbox network included")
	assert.Nil(t, net.ParseIP(host), "admin_listen names an alias, not an address: compose assigns addresses")
	assert.NotEqual(t, proxy, host, "the service name resolves on the sandbox network too")
	if name := st.containerNames[proxy]; name != "" {
		assert.NotEqual(t, name, host, "the container name resolves on the sandbox network too")
	}

	assert.NotContains(t, nets[key], host, "the admin alias is not on the sandbox network")
	var elsewhere bool
	for n, aliases := range nets {
		if n != key && slices.Contains(aliases, host) {
			elsewhere = true
		}
	}
	assert.True(t, elsewhere, "%s has the alias %q on a network other than the sandbox network", proxy, host)

	adminURL := defaultOf(cfg.Sandbox.Proxy.AdminURL)
	assert.Equal(t, "http://"+net.JoinHostPort(host, port), adminURL, "the server reaches the admin API where it listens")
}

// defaultOf returns the default of a "${VAR:-default}" value, and any other
// value as it is.
func defaultOf(v string) string {
	if m := interpolated.FindStringSubmatch(v); m != nil {
		return m[1]
	}
	return v
}

// Forgejo is on a private address in this stack, and it is the only host
// that may be: allow_private would let every allowlisted name that resolves
// to a private address reach this machine's networks.
func TestOnlyForgejoMayBePrivate(t *testing.T) {
	_, cfg := load(t)
	p := cfg.Sandbox.Proxy
	assert.False(t, p.AllowPrivate, "allow_private opens private addresses to every allowlisted host")
	u, err := url.Parse(defaultOf(cfg.Forges.Forgejo.BaseURL))
	require.NoError(t, err)
	assert.Equal(t, []string{u.Hostname()}, p.PrivateHosts)
}

// fakeKey stands in for a secrets key: an obviously fake fixed value.
const fakeKey = "fake-secrets-key-of-the-compose-test-0123456789abcdef"

// envFile reads the NAME=value lines of an env file, as compose and the
// shell's `set -a; . file` read the plain lines these files keep to.
func envFile(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	out := map[string]string{}
	n := 0
	for line := range strings.Lines(string(b)) {
		n++
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		// The line itself is not shown: it may hold a key.
		require.True(t, ok, "%s: line %d is not NAME=value", path, n)
		out[name] = value
	}
	return out
}

func lookupIn(env map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := env[name]
		return v, ok
	}
}

// secretsKeyOf is the secrets.key of a kojo.yaml as written, before kōjō
// substitutes its variables.
func secretsKeyOf(t *testing.T, raw []byte) string {
	t.Helper()
	var doc struct {
		Secrets struct {
			Key string `yaml:"key"`
		} `yaml:"secrets"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	return doc.Secrets.Key
}

// TestDevConfigNamesTheSecretsKey: the dev stack's kojo.yaml needs the key
// that scripts/dev-sbx.sh keeps in .env.dev, so a stack that lost it does
// not start without one; the single-VM install's kojo.yaml names it with an
// empty default, so an install starts without it (no MCP server can then be
// connected) and takes it once .env sets it.
func TestDevConfigNamesTheSecretsKey(t *testing.T) {
	raw, err := os.ReadFile(configFile)
	require.NoError(t, err)
	assert.True(t, secretsKeyOf(t, raw) == "${KOJO_SECRETS_KEY}", "kojo.dev.yaml needs the variable")
	env := envFile(t, "../../deploy/compose/dev.env")
	// What scripts/dev-sbx.sh generates besides the key, as CI's check of
	// the sample configs stands in for it.
	env["FORGEJO_TOKEN"] = "placeholder-0123456789"
	env["SENTRY_CLIENT_SECRET"] = "placeholder-0123456789abcdef0123456789abcdef"
	env["DATABASE_URL"] = "postgres://kojo@localhost/kojo"
	_, err = config.Parse(raw, lookupIn(env))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "KOJO_SECRETS_KEY", "the stack does not start without its key")
	env["KOJO_SECRETS_KEY"] = fakeKey
	b, err := config.Parse(raw, lookupIn(env))
	require.NoError(t, err)
	assert.True(t, b.Secrets.Key == fakeKey, "secrets.key is the key of .env.dev")

	raw, err = os.ReadFile("../../deploy/compose/kojo.yaml")
	require.NoError(t, err)
	assert.True(t, secretsKeyOf(t, raw) == "${KOJO_SECRETS_KEY:-}", "kojo.yaml names the variable with an empty default")
	env = envFile(t, "../../deploy/compose/.env.example")
	b, err = config.Parse(raw, lookupIn(env))
	require.NoError(t, err, "the single-VM install starts without the variable")
	assert.Zero(t, len(b.Secrets.Key), "and without a key")
	env["KOJO_SECRETS_KEY"] = fakeKey
	b, err = config.Parse(raw, lookupIn(env))
	require.NoError(t, err)
	assert.True(t, b.Secrets.Key == fakeKey, "secrets.key is the key of .env")
}

const devScript = "../../scripts/dev-sbx.sh"

// scriptFunc returns the definition of the shell function name in the
// script's source: from "name() {" to the "}" that starts a line.
func scriptFunc(t *testing.T, src, name string) string {
	t.Helper()
	fn := regexp.MustCompile(`(?ms)^` + name + `\(\) \{(?:[^\n]*\}$|\n.*?^\}$)`).FindString(src)
	require.NotEmpty(t, fn, "the script defines %s", name)
	return fn
}

func devScriptSource(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(devScript)
	require.NoError(t, err)
	return string(b)
}

// keyLines returns the KOJO_SECRETS_KEY values of an env file.
func keyLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	var keys []string
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(strings.TrimRight(line, "\n"), "KOJO_SECRETS_KEY="); ok {
			keys = append(keys, v)
		}
	}
	return keys
}

var hexKey = regexp.MustCompile(`^[0-9a-f]{64}$`)

// TestDevStackKeepsItsSecretsKey runs the part of scripts/dev-sbx.sh that
// writes .env.dev, twice, as two starts of the stack do: the first start
// generates a key, a later one keeps it while the Forgejo tokens and the
// Sentry secret are replaced, since a new key would leave the logins stored
// in the stack's Postgres unreadable. The key is never printed: neither run
// writes anything, and the tests compare keys without showing them.
func TestDevStackKeepsItsSecretsKey(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed: scripts/dev-sbx.sh was not run")
	}
	src := devScriptSource(t)
	fn := scriptFunc(t, src, "die") + "\n" + scriptFunc(t, src, "write_generated") + "\n"
	generated := filepath.Join(t.TempDir(), ".env.dev")
	start := func(lines string) {
		t.Helper()
		script := fn + "set -euo pipefail\ngenerated=\"$1\"\nwrite_generated \"$2\"\n"
		out, err := exec.CommandContext(t.Context(), bash, "-c", script, "dev-sbx", generated, lines).CombinedOutput()
		require.NoError(t, err, "write_generated failed (%d bytes of output)", len(out))
		assert.Zero(t, len(out), "write_generated prints nothing")
	}

	// The file an earlier version of the script wrote: no key.
	require.NoError(t, os.WriteFile(generated, []byte("FORGEJO_TOKEN=old\nSENTRY_CLIENT_SECRET=old\n"), 0o644))
	start("FORGEJO_TOKEN=first\nSENTRY_CLIENT_SECRET=first")
	keys := keyLines(t, generated)
	require.Equal(t, 1, len(keys), "one key line")
	first := keys[0]
	assert.True(t, hexKey.MatchString(first), "a new key is 64 hex characters (32 random bytes)")
	env := envFile(t, generated)
	assert.Equal(t, "first", env["FORGEJO_TOKEN"])
	assert.Equal(t, "first", env["SENTRY_CLIENT_SECRET"])
	info, err := os.Stat(generated)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "only its owner reads the key")

	start("FORGEJO_TOKEN=second\nSENTRY_CLIENT_SECRET=second")
	keys = keyLines(t, generated)
	require.Equal(t, 1, len(keys), "one key line")
	assert.True(t, keys[0] == first, "a later start keeps the key")
	env = envFile(t, generated)
	assert.Equal(t, "second", env["FORGEJO_TOKEN"], "the rest is written anew")
	assert.Equal(t, "second", env["SENTRY_CLIENT_SECRET"])

	// A key someone put there is kept as it is: kōjō's loader checks it.
	require.NoError(t, os.WriteFile(generated, []byte("FORGEJO_TOKEN=x\nKOJO_SECRETS_KEY="+fakeKey+"\n"), 0o600))
	start("FORGEJO_TOKEN=third")
	keys = keyLines(t, generated)
	require.Equal(t, 1, len(keys), "one key line")
	assert.True(t, keys[0] == fakeKey, "the key that was there is kept")

	// --down deletes .env.dev with the stack's database; the next start
	// begins from an empty file and makes a new key.
	require.NoError(t, os.WriteFile(generated, nil, 0o644))
	start("FORGEJO_TOKEN=fourth")
	keys = keyLines(t, generated)
	require.Equal(t, 1, len(keys))
	assert.True(t, hexKey.MatchString(keys[0]) && keys[0] != first, "an empty file gets a new key")
}

// TestDevScriptNeverShowsTheSecretsKey reads scripts/dev-sbx.sh: outside
// write_generated, the key is only exported to the kōjō it runs on the host
// (the sbx mode; in compose, kōjō reads .env.dev itself), and the script
// never traces its commands, which would print it.
func TestDevScriptNeverShowsTheSecretsKey(t *testing.T) {
	whole := devScriptSource(t)
	src := strings.Replace(whole, scriptFunc(t, whole, "write_generated"), "", 1)
	var uses []string
	for line := range strings.Lines(src) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Contains(line, "secrets_key") || strings.Contains(line, "KOJO_SECRETS_KEY") {
			uses = append(uses, line)
		}
	}
	assert.Equal(t, []string{`export KOJO_SECRETS_KEY="$secrets_key"`}, uses)
	assert.NotRegexp(t, `(?m)^\s*set\s+(-[a-wyz]*x|-o\s+xtrace)|bash\s+-x`, whole, "the script does not trace its commands")
	assert.Regexp(t, `(?m)^write_generated "`, src, "the script writes .env.dev with write_generated")
}

// The kōjō and kojo-proxy containers of the docker mode read .env.dev, where
// the script keeps the key; TestDevProxyGetsNoSecretsKey checks that the
// proxy's environment puts a placeholder in its place.
func TestDevContainersReadTheGeneratedEnv(t *testing.T) {
	b, err := os.ReadFile(composeFiles[1])
	require.NoError(t, err)
	var c struct {
		Services map[string]struct {
			EnvFile []struct {
				Path string `yaml:"path"`
			} `yaml:"env_file"`
		} `yaml:"services"`
	}
	require.NoError(t, yaml.Unmarshal(b, &c))
	for _, name := range []string{"kojo", proxy} {
		var paths []string
		for _, f := range c.Services[name].EnvFile {
			paths = append(paths, f.Path)
		}
		assert.Contains(t, paths, ".env.dev", "%s reads .env.dev", name)
	}
}

// serviceEnvironment is the environment entries of a service of
// docker-compose.dev.yml, merge keys applied, as written (before compose
// substitutes its variables).
func serviceEnvironment(t *testing.T, service string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(composeFiles[1])
	require.NoError(t, err)
	var c struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	require.NoError(t, yaml.Unmarshal(b, &c))
	svc, ok := c.Services[service]
	require.True(t, ok, "docker-compose.dev.yml has the service %s", service)
	return svc.Environment
}

var composeVar = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// containerEnv is the environment compose gives a container of the stack:
// dev.env, then .env.dev (stand-ins for what scripts/dev-sbx.sh writes, the
// key included), then the service's environment entries, which win, with
// ${NAME} and ${NAME:-default} taken from the two env files as the script's
// --env-file flags give them to compose.
func containerEnv(t *testing.T, service string) map[string]string {
	t.Helper()
	env := envFile(t, "../../deploy/compose/dev.env")
	env["FORGEJO_TOKEN"] = "placeholder-0123456789"
	env["SENTRY_CLIENT_SECRET"] = "placeholder-0123456789abcdef0123456789abcdef"
	env["KOJO_SECRETS_KEY"] = fakeKey
	files := maps.Clone(env)
	for name, value := range serviceEnvironment(t, service) {
		env[name] = composeVar.ReplaceAllStringFunc(value, func(ref string) string {
			m := composeVar.FindStringSubmatch(ref)
			if v := files[m[1]]; v != "" {
				return v
			}
			return m[3]
		})
	}
	return env
}

// TestDevProxyGetsNoSecretsKey: kojo-proxy reads .env.dev, where the
// stack's secrets key is, and the same kojo.dev.yaml as the server, which
// names the variable. Its own environment entry, which compose takes over
// env_file, replaces the key with a placeholder that is too short to be one:
// the proxy's loader takes the file with it (it reads sandbox.proxy only),
// and the server's refuses it for its length, so the placeholder can never
// serve as a key. The server keeps the key of .env.dev.
func TestDevProxyGetsNoSecretsKey(t *testing.T) {
	placeholder, ok := serviceEnvironment(t, proxy)["KOJO_SECRETS_KEY"]
	require.True(t, ok, "the proxy's environment replaces KOJO_SECRETS_KEY")
	assert.NotEmpty(t, placeholder, "an empty value counts as unset, and the proxy would not start")
	assert.Less(t, len(placeholder), secrets.MinKeyBytes, "the placeholder is too short to be a key")
	_, ok = serviceEnvironment(t, "kojo")["KOJO_SECRETS_KEY"]
	assert.False(t, ok, "the server's environment does not replace the key")

	raw, err := os.ReadFile(configFile)
	require.NoError(t, err)
	env := containerEnv(t, proxy)
	require.True(t, env["KOJO_SECRETS_KEY"] == placeholder, "the proxy's container gets the placeholder, not the key of .env.dev")
	_, err = config.ParseProxy(raw, lookupIn(env))
	require.NoError(t, err, "kojo-proxy starts with the placeholder")

	_, err = config.Parse(raw, lookupIn(env))
	require.Error(t, err, "the server's loader refuses the placeholder")
	assert.Contains(t, err.Error(), fmt.Sprintf("secrets.key is %d bytes: it must be at least %d bytes", len(placeholder), secrets.MinKeyBytes))

	b, err := config.Parse(raw, lookupIn(containerEnv(t, "kojo")))
	require.NoError(t, err)
	assert.True(t, b.Secrets.Key == fakeKey, "the server's container gets the key of .env.dev")
}
