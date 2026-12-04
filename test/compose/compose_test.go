// Package compose_test reads the development stack's compose files and its
// kojo.yaml and checks what keeps a sandbox inside on the docker driver: the
// sandbox network has no way out and no address of the host, kojo-proxy is
// the only service on it, and the proxy's admin API does not listen there.
package compose_test

import (
	"maps"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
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
