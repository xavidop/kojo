// Package netguard is what kojo-proxy and the MCP client share to keep
// their outgoing connections off the host's own network: which addresses
// are public, which are never allowed, and how a host matches a pattern.
package netguard

import (
	"net"
	"strings"
)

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

// never lists what no host, listed or not, may resolve to: the link-local
// ranges (cloud metadata services live there), and the metadata addresses of
// Alibaba Cloud and of AWS over IPv6. Link-local multicast is refused with
// them (neverAllowed): 224.0.0.0/24, and every IPv6 multicast address of
// link-local scope, which is ff02::/16 and the same with any flag bits
// (ff12::/16 to fff2::/16).
var never = mustCIDRs(
	"169.254.0.0/16",
	"fe80::/10",
	"100.100.100.200/32",
	"fd00:ec2::254/128", // AWS instance metadata over IPv6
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

func inAny(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// v4 returns the IPv4 address ip is, or embeds as IPv4-mapped or NAT64.
func v4(ip net.IP) net.IP {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4
	}
	if nat64.Contains(ip) {
		return net.IP(ip[12:16])
	}
	return ip
}

// Public reports whether ip is an address on the public internet.
func Public(ip net.IP) bool {
	ip = v4(ip)
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	return !inAny(ip, reserved)
}

// neverAllowed reports whether ip is refused even for a host that may
// resolve to private addresses.
func neverAllowed(ip net.IP) bool {
	ip = v4(ip)
	return ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || inAny(ip, never)
}

// Allowed reports whether a connection to ip may be made: never for the
// always-refused addresses, and for the non-public ones only when private
// is set.
func Allowed(ip net.IP, private bool) bool {
	if ip == nil || neverAllowed(ip) {
		return false
	}
	return private || Public(ip)
}

// NormalizeHost prepares a host for matching: lower case, no brackets, no
// trailing dot.
func NormalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
}

// MatchHost reports whether host (normalized) matches pattern (normalized):
// the same name, or any subdomain of example.com for "*.example.com".
func MatchHost(pattern, host string) bool {
	if pattern == host {
		return true
	}
	if suffix, ok := strings.CutPrefix(pattern, "*"); ok && strings.HasPrefix(suffix, ".") {
		return len(host) > len(suffix) && strings.HasSuffix(host, suffix)
	}
	return false
}
