package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// hostGatewayName is the name Docker resolves to the host.
	hostGatewayName = "host.docker.internal"
	// relayAlias is the relay's DNS name on the sandbox network.
	relayAlias = "kojo-relay"
	// relayPort is the port the relay listens on.
	relayPort = "3128"
	// relayUplink is the network that gives the relay a route to the host.
	relayUplink = "bridge"
	// inhibitIPv4 is the bridge driver option that keeps Docker from giving
	// the host an address on a network. An internal network still gets one
	// by default (its gateway), and through it a sandbox reaches every
	// service of the Docker host that listens on all interfaces.
	inhibitIPv4 = "com.docker.network.bridge.inhibit_ipv4"
)

// topology is how sandboxes reach the proxy, decided once per proxy
// endpoint.
//
// There are three outcomes:
//
//   - Internal network, proxy attached to it. This is docker compose: the
//     kojo container sits on the sandbox network and on the default one, and
//     sandboxes use its service name. Enforced.
//   - Internal network, proxy elsewhere (kojo serve on the host). A container
//     on an internal network has no route to the host, so the driver starts
//     a relay container attached to both the sandbox network and the default
//     bridge. It forwards one TCP port to the proxy and nothing else, so the
//     proxy stays the only way out. Enforced.
//   - A network the operator named that is not internal. Sandboxes have a
//     route to the internet next to the proxy. Not enforced.
//
// Enforced also needs the host to have no address on the network. Docker
// gives the bridge of an internal network a gateway address unless the
// network is created with inhibitIPv4, and a sandbox then connects to the
// host's own services at that address: kōjō's API, Postgres, anything
// listening on all interfaces. The network the driver creates has none; a
// configured network that has one is reported as not enforced.
type topology struct {
	// endpoint is the proxy URL the Controller advertised when this was
	// decided. A different one means deciding again.
	endpoint string
	network  string
	// proxyHost is host:port of the proxy as a sandbox must address it.
	proxyHost string
	// relay is the relay container's name, empty when none is needed.
	relay string
	// addHost: sandbox containers need host.docker.internal mapped.
	addHost  bool
	enforced bool
	detail   string
}

// cachedTopology returns the topology decided earlier, or decides it now.
// Exec uses it: it must not ask the proxy for its endpoint, or start a
// probe container, for every command.
func (d *Driver) cachedTopology(ctx context.Context) (*topology, error) {
	d.mu.Lock()
	t := d.topo
	d.mu.Unlock()
	if t != nil {
		return t, nil
	}
	return d.topology(ctx, "", false)
}

// topology returns how sandboxes reach the proxy at endpoint (asked from
// the Controller when empty), setting up the network and the relay on first
// use and again when the endpoint changed. With verify, an existing relay
// is checked and repaired, which Create and Health ask for.
func (d *Driver) topology(ctx context.Context, endpoint string, verify bool) (*topology, error) {
	if endpoint == "" {
		ep, err := d.opts.Proxy.Endpoint(ctx)
		if err != nil {
			return nil, fmt.Errorf("docker: proxy endpoint: %w", err)
		}
		endpoint = ep.URL
	}
	d.topoMu.Lock()
	defer d.topoMu.Unlock()
	d.mu.Lock()
	t := d.topo
	d.mu.Unlock()
	if t != nil && t.endpoint == endpoint {
		if !verify || t.relay == "" {
			return t, nil
		}
		if d.relayRunning(ctx, t.relay, t.network) {
			return t, nil
		}
		d.log.Warn("docker relay is gone; starting it again", "relay", t.relay)
	}
	t, err := d.resolveTopology(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.topo = t
	d.mu.Unlock()
	d.log.Info("docker sandbox network ready", "network", t.network, "egress_enforced", t.enforced, "detail", t.detail)
	return t, nil
}

func (d *Driver) resolveTopology(ctx context.Context, endpoint string) (*topology, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() == "" {
		return nil, fmt.Errorf("docker: proxy endpoint %q is not an http://host:port URL", endpoint)
	}
	host, port := u.Hostname(), u.Port()
	if port == "" {
		port = "80"
	}
	network, info, err := d.ensureNetwork(ctx)
	if err != nil {
		return nil, err
	}
	t := &topology{endpoint: endpoint, network: network}
	onHost := isHostAddress(host)

	if !info.internal {
		if onHost {
			host, t.addHost = hostGatewayName, true
		}
		t.proxyHost = net.JoinHostPort(host, port)
		t.detail = fmt.Sprintf("network %q is not internal, so sandboxes can reach the internet without the proxy: the egress allowlist is advisory", network)
		return t, nil
	}

	// An internal network where the host has an address is set up as one
	// without, but not called enforced: sandboxes reach the host there.
	t.enforced = len(info.gateways) == 0
	enforcement := "egress enforced"
	if !t.enforced {
		enforcement = fmt.Sprintf("egress NOT enforced: internal network %q gives the Docker host the address %s, where sandboxes reach the host's own services without the proxy; the egress allowlist is advisory. Recreate the network with -o %s=true",
			network, strings.Join(info.gateways, ", "), inhibitIPv4)
		if d.opts.Network == "" {
			enforcement += fmt.Sprintf(" (remove it with docker network rm %s while no sandbox runs: kōjō creates it again)", network)
		}
	}
	if !onHost {
		direct := net.JoinHostPort(host, port)
		ok, err := d.probe(ctx, network, host, port)
		if err != nil {
			return nil, err
		}
		if ok {
			t.proxyHost = direct
			t.detail = fmt.Sprintf("%s: internal network %q, proxy reachable on it at %s", enforcement, network, direct)
			return t, nil
		}
	} else {
		host = hostGatewayName
	}

	target := net.JoinHostPort(host, port)
	relay, err := d.ensureRelay(ctx, network, target)
	if err != nil {
		return nil, err
	}
	if err := d.waitRelay(ctx, network, target); err != nil {
		return nil, err
	}
	t.relay = relay
	t.proxyHost = net.JoinHostPort(relayAlias, relayPort)
	t.detail = fmt.Sprintf("%s: internal network %q, proxy reached through relay container %s (forwards to %s only)", enforcement, network, relay, target)
	return t, nil
}

// isHostAddress reports whether the proxy address names the machine the
// proxy runs on rather than something a container can resolve: loopback, a
// wildcard, or Docker's own name for the host.
func isHostAddress(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", hostGatewayName, "gateway.docker.internal":
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

// networkInfo is what the driver reads about the sandbox network.
type networkInfo struct {
	// internal: Docker gives the network no route out.
	internal bool
	// gateways are the addresses the host has on the network.
	gateways []string
}

// ensureNetwork returns the sandbox network and what it is. The default
// network is created on first use, internal and without an address for the
// host; a configured one must exist.
func (d *Driver) ensureNetwork(ctx context.Context) (string, networkInfo, error) {
	name, managed := d.opts.Network, false
	if name == "" {
		name, managed = DefaultNetwork, true
	}
	for range 2 {
		out, err := d.cli.run(ctx, "network", "inspect", "--format", "{{.Internal}}\t{{json .IPAM.Config}}", name)
		if err == nil {
			internal, config, _ := strings.Cut(out, "\t")
			gateways, err := gatewaysOf(config)
			if err != nil {
				return "", networkInfo{}, fmt.Errorf("docker: inspect network %s: %w", name, err)
			}
			return name, networkInfo{internal: internal == "true", gateways: gateways}, nil
		}
		if !isNotFound(err) {
			return "", networkInfo{}, fmt.Errorf("docker: inspect network %s: %w", name, err)
		}
		if !managed {
			return "", networkInfo{}, fmt.Errorf("docker: network %q does not exist: create it (with --internal and -o %s=true to enforce egress) or leave sandbox.docker.network empty", name, inhibitIPv4)
		}
		_, err = d.cli.run(ctx, "network", "create", "--internal", "--opt", inhibitIPv4+"=true", "--label", labelManaged+"=true", name)
		if err != nil && !isConflict(err) {
			return "", networkInfo{}, fmt.Errorf("docker: create network %s: %w", name, err)
		}
	}
	return "", networkInfo{}, fmt.Errorf("docker: network %s cannot be created", name)
}

// gatewaysOf reads the gateways out of a network's IPAM configuration as
// `docker network inspect` prints it in JSON. JSON, because the template
// {{.Gateway}} prints "invalid IP" for a network without one since Docker
// typed the field as an address.
func gatewaysOf(config string) ([]string, error) {
	config = strings.TrimSpace(config)
	if config == "" {
		return nil, nil
	}
	var pools []struct {
		Gateway string
	}
	if err := json.Unmarshal([]byte(config), &pools); err != nil {
		return nil, fmt.Errorf("read IPAM configuration: %w", err)
	}
	var gateways []string
	for _, p := range pools {
		if p.Gateway != "" {
			gateways = append(gateways, p.Gateway)
		}
	}
	return gateways, nil
}

// probeScript asks host:port for /healthz and prints the first bytes of the
// answer. It runs in the relay image, which has sh and socat.
const probeScript = `printf 'GET /healthz HTTP/1.0\r\n\r\n' | socat -t 3 - "TCP:$0:$1,connect-timeout=3" 2>/dev/null | head -c 256`

// probe reports whether something answers HTTP at host:port for a container
// on network. It runs a throwaway container, which is the only way to see a
// network from the inside.
func (d *Driver) probe(ctx context.Context, network, host, port string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, d.opts.ReadyTimeout)
	defer cancel()
	out, err := d.cli.run(ctx, "run", "--rm", "--network", network, "--entrypoint", "sh",
		d.opts.RelayImage, "-c", probeScript, host, port)
	if err != nil {
		var ce *cliError
		if errors.As(err, &ce) && ce.code != 125 {
			return false, nil
		}
		return false, fmt.Errorf("docker: cannot probe the sandbox network (image %s): %w", d.opts.RelayImage, err)
	}
	return strings.HasPrefix(out, "HTTP/1."), nil
}

func relayName(network string) string { return relayAlias + "-" + network }

// The relay's bounds. relayMaxChildren is the connections it carries at
// once, one socat child each: kojo-proxy allows 64 per sandbox
// (sandbox.proxy.max_conns_per_sandbox), so this is 16 sandboxes at their
// cap. The pids limit leaves room for the listening process. A socat child
// with an open connection took about 160 KiB (139 MiB for 899 of them,
// alpine/socat 1.8.1.3 on Docker Desktop, 2026-12-05), so 1024 fit in the
// memory limit.
const (
	relayMaxChildren = 1024
	relaySpareProcs  = 16
	relayMemory      = "256m"
)

// relayRunning reports whether the relay is up and attached to network.
func (d *Driver) relayRunning(ctx context.Context, name, network string) bool {
	out, err := d.cli.run(ctx, "container", "inspect", "--format",
		"{{.State.Running}}\t{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}", name)
	if err != nil {
		return false
	}
	running, networks, _ := strings.Cut(out, "\t")
	return running == "true" && hasWord(networks, network)
}

func hasWord(list, word string) bool {
	for w := range strings.FieldsSeq(list) {
		if w == word {
			return true
		}
	}
	return false
}

// ensureRelay makes sure the relay of network forwards to target and runs.
// The relay is one socat process: it accepts connections on the sandbox
// network and opens one to target for each, in a child process. It has no
// capabilities, a read-only root and no shell access from the sandboxes.
// Its processes and memory are bounded, so sandboxes that open connections
// without end stop at relayMaxChildren (socat then waits for one to end
// before it accepts more) instead of filling the host with processes.
func (d *Driver) ensureRelay(ctx context.Context, network, target string) (string, error) {
	name := relayName(network)
	out, err := d.cli.run(ctx, "container", "inspect", "--format",
		"{{index .Config.Labels \""+labelRelayTo+"\"}}\t{{index .Config.Labels \""+labelRelay+"\"}}", name)
	switch {
	case err == nil:
		to, owner, _ := strings.Cut(out, "\t")
		if owner != network {
			return "", fmt.Errorf("docker: a container named %s exists and is not this network's relay; remove it", name)
		}
		if to == target && d.relayRunning(ctx, name, network) {
			return name, nil
		}
		if _, err := d.cli.run(ctx, "rm", "--force", name); err != nil && !isNotFound(err) {
			return "", fmt.Errorf("docker: replace relay: %w", err)
		}
	case !isNotFound(err):
		return "", fmt.Errorf("docker: inspect relay: %w", err)
	}

	createCtx, cancel := context.WithTimeout(ctx, d.opts.ReadyTimeout)
	defer cancel()
	_, err = d.cli.run(createCtx, "create",
		"--name", name,
		"--label", labelRelay+"="+network,
		"--label", labelRelayTo+"="+target,
		"--restart", "unless-stopped",
		"--network", relayUplink,
		"--add-host", hostGatewayName+":host-gateway",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--read-only",
		"--user", "65534:65534",
		"--pids-limit", strconv.Itoa(relayMaxChildren+relaySpareProcs),
		"--memory", relayMemory,
		"--entrypoint", "socat",
		d.opts.RelayImage,
		"TCP-LISTEN:"+relayPort+",fork,reuseaddr,max-children="+strconv.Itoa(relayMaxChildren), "TCP:"+target+",connect-timeout=10",
	)
	if isConflict(err) {
		// Another kojo process created it in the meantime.
		if d.relayRunning(ctx, name, network) {
			return name, nil
		}
		return "", fmt.Errorf("docker: relay %s is being set up by another process: %w", name, err)
	}
	if err != nil {
		return "", fmt.Errorf("docker: create relay (image %s): %w", d.opts.RelayImage, err)
	}
	if _, err := d.cli.run(ctx, "network", "connect", "--alias", relayAlias, network, name); err != nil {
		_, _ = d.cli.run(context.WithoutCancel(ctx), "rm", "--force", name)
		return "", fmt.Errorf("docker: attach relay to %s: %w", network, err)
	}
	if _, err := d.cli.run(ctx, "start", name); err != nil {
		_, _ = d.cli.run(context.WithoutCancel(ctx), "rm", "--force", name)
		return "", fmt.Errorf("docker: start relay: %w", err)
	}
	return name, nil
}

// waitRelay waits until the proxy answers through the relay, as a sandbox
// will see it. It fails with what to check when it never does.
func (d *Driver) waitRelay(ctx context.Context, network, target string) error {
	deadline := time.Now().Add(20 * time.Second)
	for {
		ok, err := d.probe(ctx, network, relayAlias, relayPort)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("docker: the proxy does not answer at %s from the relay container: check that kojo-proxy listens on an address Docker containers can reach (not only 127.0.0.1 on Linux) and that the host firewall allows it; or attach the proxy to network %q; or set sandbox.docker.network to a non-internal network to run without egress enforcement", target, network)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Teardown removes what the driver set up around sandboxes: the relay
// container of its network and, when the driver created the network and
// nothing is attached to it any more, the network. Sandboxes are not
// touched: Destroy or Reap them first. Tests use it; a deployment has no
// reason to.
func (d *Driver) Teardown(ctx context.Context) error {
	d.topoMu.Lock()
	defer d.topoMu.Unlock()
	d.mu.Lock()
	d.topo = nil
	d.mu.Unlock()
	network := d.opts.Network
	if network == "" {
		network = DefaultNetwork
	}
	var errs []error
	if _, err := d.cli.run(ctx, "rm", "--force", relayName(network)); err != nil && !isNotFound(err) {
		errs = append(errs, fmt.Errorf("docker: remove relay: %w", err))
	}
	if d.opts.Network == "" {
		out, err := d.cli.run(ctx, "network", "inspect", "--format",
			"{{index .Labels \""+labelManaged+"\"}}\t{{len .Containers}}", network)
		if err == nil && out == "true\t0" {
			if _, err := d.cli.run(ctx, "network", "rm", network); err != nil && !isNotFound(err) {
				errs = append(errs, fmt.Errorf("docker: remove network: %w", err))
			}
		}
	}
	return errors.Join(errs...)
}
