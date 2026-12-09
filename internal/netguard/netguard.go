// Package netguard is what kojo-proxy and the MCP client share to keep
// their outgoing connections off the host's own network: which addresses
// are public, which are never allowed, and how a host matches a pattern.
// It also holds what kōjō uses to take a host as it is written: LowerASCII
// lower-cases A to Z and nothing else; ASCIIHost tells a host that holds a
// byte outside ASCII or a '%', which kojo-proxy, the MCP client and the
// resolver of named credentials match against no list and send no
// credential; Printable shows such a host escaped; and XNForm ends the
// refusals of one that validation, the resolver of named credentials and
// the MCP client give.
package netguard

import (
	"fmt"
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

// LowerASCII lower-cases the letters A to Z of s and changes nothing else.
// A host is compared as it is written: strings.ToLower would also apply
// Unicode's case rules, which take U+0130 for "i" and the Kelvin sign
// (U+212A) for "k", so a host that names another domain once net/http has
// mapped it to its xn-- form would match an entry written in ASCII.
func LowerASCII(s string) string {
	i := 0
	for i < len(s) && (s[i] < 'A' || s[i] > 'Z') {
		i++
	}
	if i == len(s) {
		return s
	}
	b := []byte(s)
	for ; i < len(b); i++ {
		if c := b[i]; c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// ASCIIHost reports whether host, as url.Parse gives it (escapes decoded),
// is one kōjō matches against a list or sends a credential to: it holds no
// byte outside ASCII and no '%'. net/http maps a host outside ASCII to its
// xn-- form before it dials, so such a host is not the name it is written
// as; an internationalized name is written in its xn-- form.
func ASCIIHost(host string) bool {
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 || host[i] == '%' {
			return false
		}
	}
	return true
}

// XNForm ends the refusal of a host written outside ASCII that validation
// (internal/config), the resolver of named credentials (internal/mcplogin)
// and the MCP client (internal/mcpclient) give. kojo-proxy's 403 does not
// end in it, and a history eval drops such an egress entry with no
// message.
const XNForm = "write an internationalized name in its xn-- form"

// Printable is s with each byte that is a control character, a space,
// outside ASCII or '%' written as %XX, and every other byte as it is: what
// a message, a log line or an audit entry shows of a host, or a name,
// kōjō did not choose, so that one written outside ASCII never reads like
// an ASCII one (U+0130 beside an ASCII host) and cannot turn the text
// around (U+202E). A '%' is written %25, so a host that holds the text
// %C4%B0 does not read like the one that holds U+0130.
func Printable(s string) string {
	if !strings.ContainsFunc(s, notPrintable) {
		return s
	}
	var b strings.Builder
	for i := range len(s) {
		if c := s[i]; c <= ' ' || c >= 0x7f || c == '%' {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// notPrintable is a character Printable escapes: a control character, a
// space, '%', or anything outside ASCII (a byte that is not UTF-8 reads as
// U+FFFD).
func notPrintable(c rune) bool { return c <= ' ' || c >= 0x7f || c == '%' }

// NormalizeHost prepares a host for matching: A to Z lower-cased (nothing
// else), no brackets, no trailing dot.
func NormalizeHost(host string) string {
	return strings.TrimSuffix(LowerASCII(strings.Trim(host, "[]")), ".")
}

// MatchHost reports whether host (normalized) matches pattern (normalized):
// the same name, or any subdomain of example.com for "*.example.com". A host
// that holds a byte outside ASCII or a '%' matches nothing (ASCIIHost).
func MatchHost(pattern, host string) bool {
	if !ASCIIHost(host) {
		return false
	}
	if pattern == host {
		return true
	}
	if suffix, ok := strings.CutPrefix(pattern, "*"); ok && strings.HasPrefix(suffix, ".") {
		return len(host) > len(suffix) && strings.HasSuffix(host, suffix)
	}
	return false
}
