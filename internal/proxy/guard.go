package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"
)

// ErrBlockedAddress marks a destination the proxy refuses to dial because it
// resolves to a loopback, link-local, private or otherwise non-public
// address. It stops a sandbox from using an allowlisted name to reach the
// cloud metadata service, the host, or the network kojo itself runs in.
var ErrBlockedAddress = errors.New("proxy: destination address is not public")

// reserved lists the non-public ranges net.IP has no predicate for.
var reserved = mustCIDRs(
	"0.0.0.0/8",       // "this network"
	"100.64.0.0/10",   // carrier-grade NAT
	"192.0.0.0/24",    // IETF protocol assignments
	"192.0.2.0/24",    // documentation
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // documentation
	"203.0.113.0/24",  // documentation
	"240.0.0.0/4",     // reserved, and broadcast
	"2001:db8::/32",   // documentation
)

// nat64 is the well-known prefix that embeds an IPv4 address.
var nat64 = mustCIDRs("64:ff9b::/96")[0]

func mustCIDRs(cidrs ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		out = append(out, n)
	}
	return out
}

// publicIP reports whether ip is an address on the public internet.
func publicIP(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	} else if nat64.Contains(ip) {
		return publicIP(net.IP(ip[12:16]))
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, n := range reserved {
		if n.Contains(ip) {
			return false
		}
	}
	return true
}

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
	resolve      Resolver
	allowPrivate bool
	timeout      time.Duration
}

func (g *guard) dialer() *net.Dialer {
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
			return g.check(net.ParseIP(host))
		},
	}
}

func (g *guard) check(ip net.IP) error {
	if ip == nil {
		return fmt.Errorf("%w: not an IP address", ErrBlockedAddress)
	}
	if !g.allowPrivate && !publicIP(ip) {
		return fmt.Errorf("%w: %s", ErrBlockedAddress, ip)
	}
	return nil
}

// DialContext connects to addr (host:port). When the host resolves to
// several addresses, all of them must pass the check: a name that mixes
// public and private addresses is refused.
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
	for _, ip := range ips {
		if err := g.check(ip); err != nil {
			return nil, err
		}
	}
	d := g.dialer()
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
