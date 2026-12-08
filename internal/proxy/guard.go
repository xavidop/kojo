package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"

	"github.com/xavidop/kojo/internal/netguard"
)

// ErrBlockedAddress marks a destination the proxy refuses to dial because it
// resolves to a loopback, link-local, private or otherwise non-public
// address. It stops a sandbox from using an allowlisted name to reach the
// cloud metadata service, the host, or the network kojo itself runs in.
var ErrBlockedAddress = errors.New("proxy: destination address is not public")

// publicIP reports whether ip is an address on the public internet.
func publicIP(ip net.IP) bool { return netguard.Public(ip) }

// Resolver looks up the addresses of a host. Options.Resolver replaces the
// system resolver with one.
type Resolver func(ctx context.Context, host string) ([]net.IP, error)

func systemResolver(ctx context.Context, host string) ([]net.IP, error) {
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}

// guard dials upstream hosts. It resolves the name itself, checks every
// address it got, and dials one of those addresses, so the address checked
// is the address connected to: a name that resolves differently a moment
// later (DNS rebinding) cannot get past it.
type guard struct {
	resolve Resolver
	// allowPrivate lets every host resolve to a non-public address.
	allowPrivate bool
	// privateHosts are the host patterns (normalized, "*.suffix" allowed)
	// that may resolve to non-public addresses when allowPrivate is off.
	privateHosts []string
	timeout      time.Duration
}

// mayBePrivate reports whether host (as dialed) may resolve to a non-public
// address.
func (g *guard) mayBePrivate(host string) bool {
	if g.allowPrivate {
		return true
	}
	host = normalizeHost(host)
	for _, p := range g.privateHosts {
		if matchHost(p, host) {
			return true
		}
	}
	return false
}

func (g *guard) dialer(private bool) *net.Dialer {
	return &net.Dialer{
		Timeout:   g.timeout,
		KeepAlive: 30 * time.Second,
		// The addresses dialed are already checked. Control checks again on
		// the socket, so the guarantee does not rest on the code above.
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			return check(net.ParseIP(host), private)
		},
	}
}

// check refuses ip unless it is public or private addresses are allowed.
func check(ip net.IP, private bool) error {
	if ip == nil {
		return fmt.Errorf("%w: not an IP address", ErrBlockedAddress)
	}
	if !netguard.Allowed(ip, private) {
		return fmt.Errorf("%w: %s", ErrBlockedAddress, ip)
	}
	return nil
}

// DialContext connects to addr (host:port). When the host resolves to
// several addresses, all of them must pass the check: a name that mixes
// public and private addresses is refused, unless the host may be private.
func (g *guard) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		ips, err = g.resolve(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("resolve %s: no addresses", host)
		}
	}
	private := g.mayBePrivate(host)
	for _, ip := range ips {
		if err := check(ip, private); err != nil {
			return nil, err
		}
	}
	d := g.dialer(private)
	var lastErr error
	for _, ip := range ips {
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}
