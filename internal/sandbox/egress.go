package sandbox

import (
	"net"
	"net/url"
	"strings"
)

// EgressHost is the allowlist entry for the host of u: its hostname,
// lower-cased, followed by u's port when the URL names one other than 443
// and 80. An entry without a port is for 443 and 80 only, so a forge on
// another port (the dev stack's Forgejo on 3000) is named with it, in the
// allowlist and in its credentials' hosts.
func EgressHost(u *url.URL) string {
	h := strings.ToLower(u.Hostname())
	switch p := u.Port(); p {
	case "", "443", "80":
		return h
	default:
		return net.JoinHostPort(h, p)
	}
}
