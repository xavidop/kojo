package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"

	"github.com/xavidop/kojo/internal/netguard"
)

// ErrBlockedAddress marks a destination the client refuses to dial: a
// loopback, private, CGNAT, unique-local or link-local address, or the cloud
// metadata address.
var ErrBlockedAddress = errors.New("mcpclient: destination address is not allowed")

// check refuses ip when it is never allowed, or not public and private
// addresses are not allowed.
func check(ip net.IP, private bool) error {
	if ip == nil {
		return fmt.Errorf("%w: not an IP address", ErrBlockedAddress)
	}
	if !netguard.Allowed(ip, private) {
		return fmt.Errorf("%w: %s", ErrBlockedAddress, ip)
	}
	return nil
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
	host = netguard.NormalizeHost(host)
	for _, p := range g.privateHosts {
		if netguard.MatchHost(netguard.NormalizeHost(p), host) {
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
