package docker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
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
//     on an internal network cannot reach the host, so the driver starts a
//     relay container attached to both the sandbox network and the default
//     bridge. It forwards one TCP port to the proxy and nothing else, so the
//     proxy stays the only way out. Enforced.
//   - A network the operator named that is not internal. Sandboxes have a
//     route to the internet next to the proxy. Not enforced.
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
	network, internal, err := d.ensureNetwork(ctx)
	if err != nil {
		return nil, err
	}
	t := &topology{endpoint: endpoint, network: network}
	onHost := isHostAddress(host)

	if !internal {
		if onHost {
			host, t.addHost = hostGatewayName, true
		}
		t.proxyHost = net.JoinHostPort(host, port)
		t.detail = fmt.Sprintf("network %q is not internal, so sandboxes can reach the internet without the proxy: the egress allowlist is advisory", network)
		return t, nil
	}

	t.enforced = true
	if !onHost {
		direct := net.JoinHostPort(host, port)
		ok, err := d.probe(ctx, network, host, port)
		if err != nil {
			return nil, err
		}
		if ok {
			t.proxyHost = direct
			t.detail = fmt.Sprintf("egress enforced: internal network %q, proxy reachable on it at %s", network, direct)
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
	t.detail = fmt.Sprintf("egress enforced: internal network %q, proxy reached through relay container %s (forwards to %s only)", network, relay, target)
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

// ensureNetwork returns the sandbox network and whether it is internal. The
// default network is created on first use; a configured one must exist.
func (d *Driver) ensureNetwork(ctx context.Context) (name string, internal bool, err error) {
	name, managed := d.opts.Network, false
	if name == "" {
		name, managed = DefaultNetwork, true
	}
	for range 2 {
		out, err := d.cli.run(ctx, "network", "inspect", "--format", "{{.Internal}}", name)
		if err == nil {
			return name, out == "true", nil
		}
		if !isNotFound(err) {
			return "", false, fmt.Errorf("docker: inspect network %s: %w", name, err)
		}
		if !managed {
			return "", false, fmt.Errorf("docker: network %q does not exist: create it (with --internal to enforce egress) or leave sandbox.docker.network empty", name)
		}
		_, err = d.cli.run(ctx, "network", "create", "--internal", "--label", labelManaged+"=true", name)
		if err != nil && !isConflict(err) {
			return "", false, fmt.Errorf("docker: create network %s: %w", name, err)
		}
	}
	return "", false, fmt.Errorf("docker: network %s cannot be created", name)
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
// network and opens one to target for each. It has no capabilities, a
// read-only root and no shell access from the sandboxes.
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
		"--entrypoint", "socat",
		d.opts.RelayImage,
		"TCP-LISTEN:"+relayPort+",fork,reuseaddr", "TCP:"+target+",connect-timeout=10",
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
