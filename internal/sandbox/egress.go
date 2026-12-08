package sandbox

import (
	"net"
	"net/url"

	"github.com/xavidop/kojo/internal/netguard"
)

// EgressHost is the allowlist entry for the host of u: its hostname with A
// to Z lower-cased and nothing else changed (netguard.LowerASCII, never
// Unicode's case rules), followed by u's port when the URL names one other
// than 443 and 80. An entry without a port is for 443 and 80 only, so a
// forge on another port (the dev stack's Forgejo on 3000) is named with it,
// in the allowlist and in its credentials' hosts. A hostname outside ASCII
// (url.Parse decodes a percent-escape) stays outside ASCII here, so it
// matches no entry written in ASCII; netguard.ASCIIHost tells such a host.
func EgressHost(u *url.URL) string {
	h := netguard.LowerASCII(u.Hostname())
	switch p := u.Port(); p {
	case "", "443", "80":
		return h
	default:
		return net.JoinHostPort(h, p)
	}
}
