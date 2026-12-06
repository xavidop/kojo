package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"time"
)

// ErrBlockedAddress marks a destination the client refuses to dial: a
// loopback, private, CGNAT, unique-local or link-local address, or the cloud
// metadata address.
var ErrBlockedAddress = errors.New("mcpclient: destination address is not allowed")

var (
	// nonPublic lists the ranges net.IP has no predicate for.
	nonPublic = mustCIDRs(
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
	// never lists what is refused even for a listed host or in dev mode.
	never = mustCIDRs(
		"169.254.0.0/16",
		"fe80::/10",
		"100.100.100.200/32", // Alibaba Cloud's metadata service
	)
	nat64 = mustCIDRs("64:ff9b::/96")[0]
)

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

func inAny(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// embedded returns the IPv4 address inside a NAT64 address, else ip.
func embedded(ip net.IP) net.IP {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4
	}
	if nat64.Contains(ip) {
		return net.IP(ip[12:16])
	}
	return ip
}

func alwaysRefused(ip net.IP) bool {
	ip = embedded(ip)
	return ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || inAny(ip, never)
}

func publicIP(ip net.IP) bool {
	ip = embedded(ip)
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	return !inAny(ip, nonPublic)
}

// check refuses ip when it is always refused, or not public and private
// addresses are not allowed.
func check(ip net.IP, private bool) error {
	if ip == nil {
		return fmt.Errorf("%w: not an IP address", ErrBlockedAddress)
	}
	if alwaysRefused(ip) || (!private && !publicIP(ip)) {
		return fmt.Errorf("%w: %s", ErrBlockedAddress, ip)
	}
	return nil
}

func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
}

// matchHost reports whether host matches a pattern: the same name, or any
// subdomain for "*.example.com".
func matchHost(pattern, host string) bool {
	pattern = normalizeHost(pattern)
	if pattern == host {
		return true
	}
	if suffix, ok := strings.CutPrefix(pattern, "*"); ok && strings.HasPrefix(suffix, ".") {
		return len(host) > len(suffix) && strings.HasSuffix(host, suffix)
	}
	return false
}

// guard dials with every address checked. It resolves the name itself and
// dials one of the addresses it checked, so DNS rebinding cannot get past
// it, and it runs on every dial, so a redirect is covered too.
type guard struct {
	resolve      func(ctx context.Context, host string) ([]net.IP, error)
	dial         func(ctx context.Context, network, addr string) (net.Conn, error) // tests only
	dev          bool
	privateHosts []string
	timeout      time.Duration
}

func (g *guard) mayBePrivate(host string) bool {
	if g.dev {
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

func (g *guard) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		resolve := g.resolve
		if resolve == nil {
			resolve = func(ctx context.Context, h string) ([]net.IP, error) {
				return net.DefaultResolver.LookupIP(ctx, "ip", h)
			}
		}
		if ips, err = resolve(ctx, host); err != nil {
			return nil, fmt.Errorf("resolve %s: %w", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("resolve %s: no addresses", host)
		}
	}
	private := g.mayBePrivate(host)
	for _, ip := range ips {
		if err := check(ip, private); err != nil {
			return nil, fmt.Errorf("%s: %w", host, err)
		}
	}
	d := &net.Dialer{
		Timeout:   g.timeout,
		KeepAlive: 30 * time.Second,
		// Checks again on the socket, so the guarantee does not rest on the
		// code above.
		Control: func(_, address string, _ syscall.RawConn) error {
			h, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			return check(net.ParseIP(h), private)
		},
	}
	var lastErr error
	for _, ip := range ips {
		target := net.JoinHostPort(ip.String(), port)
		var conn net.Conn
		if g.dial != nil {
			conn, err = g.dial(ctx, network, target)
		} else {
			conn, err = d.DialContext(ctx, network, target)
		}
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
