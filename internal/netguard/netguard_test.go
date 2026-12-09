package netguard

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPublic(t *testing.T) {
	private := []string{
		"127.0.0.1", "127.8.8.8", "::1",
		"10.0.0.1", "172.16.5.4", "172.31.255.255", "192.168.1.1",
		"169.254.169.254", "169.254.0.1", "fe80::1",
		"100.64.0.1", "0.0.0.0", "::", "0.1.2.3",
		"224.0.0.1", "ff02::1", "255.255.255.255", "240.0.0.1",
		"fc00::1", "fd12:3456::1",
		"::ffff:127.0.0.1", "::ffff:10.1.2.3", "::ffff:169.254.169.254",
		"64:ff9b::7f00:1", "64:ff9b::a9fe:a9fe",
		"192.0.2.1", "198.51.100.7", "203.0.113.9", "198.18.0.1", "2001:db8::1",
	}
	for _, s := range private {
		assert.False(t, Public(net.ParseIP(s)), s)
	}
	public := []string{"1.1.1.1", "8.8.8.8", "140.82.112.3", "2606:4700:4700::1111", "172.32.0.1", "64:ff9b::808:808"}
	for _, s := range public {
		assert.True(t, Public(net.ParseIP(s)), s)
	}
}

func TestAllowed(t *testing.T) {
	for _, s := range []string{"169.254.169.254", "169.254.0.1", "fe80::1", "100.100.100.200", "::ffff:100.100.100.200", "64:ff9b::6464:64c8", "fd00:ec2::254", "::ffff:169.254.169.254", "64:ff9b::a9fe:a9fe", "ff02::1", "224.0.0.1",
		// Link-local scope with flag bits set is link-local multicast too.
		"ff12::1", "ff32::fb", "fff2::1"} {
		ip := net.ParseIP(s)
		assert.False(t, Allowed(ip, true), "%s with private", s)
		assert.False(t, Allowed(ip, false), "%s without", s)
	}
	for _, s := range []string{"127.0.0.1", "10.0.0.1", "100.64.0.1", "fd00::1", "::1"} {
		ip := net.ParseIP(s)
		assert.True(t, Allowed(ip, true), "%s with private", s)
		assert.False(t, Allowed(ip, false), "%s without", s)
	}
	assert.True(t, Allowed(net.ParseIP("8.8.8.8"), false))
	assert.False(t, Allowed(nil, true))
}

func TestMatchHost(t *testing.T) {
	cases := []struct {
		pattern, host string
		want          bool
	}{
		{"example.com", "example.com", true},
		{"example.com", "api.example.com", false},
		{"*.example.com", "api.example.com", true},
		{"*.example.com", "a.b.example.com", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", "badexample.com", false},
		{"*.example.com", ".example.com", false},
		{"10.0.0.1", "10.0.0.1", true},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, MatchHost(tc.pattern, tc.host), "%s vs %s", tc.pattern, tc.host)
	}
}

func TestNormalizeHost(t *testing.T) {
	assert.Equal(t, "example.com", NormalizeHost("Example.COM."))
	assert.Equal(t, "::1", NormalizeHost("[::1]"))
	// Unicode's case rules take U+0130 for i and the Kelvin sign (U+212A)
	// for k: a host keeps every byte outside ASCII as it is.
	assert.Equal(t, "evil.kojo-cİ.example", NormalizeHost("EVIL.kojo-cİ.example"))
	assert.Equal(t, "evil.kojo-Ki.example", NormalizeHost("evil.kojo-Ki.example."))
	assert.Equal(t, "2001:db8::1", NormalizeHost("[2001:DB8::1]"))
}

// TestLowerASCII: only A to Z change, never by Unicode's case rules.
func TestLowerASCII(t *testing.T) {
	for in, want := range map[string]string{
		"API.Example.COM":             "api.example.com",
		"evil.kojo-cİ.example":        "evil.kojo-cİ.example",
		"evil.kojo-Ki.example":        "evil.kojo-Ki.example",
		"LOCALHOſT":                   "localhoſt",
		"ÉVIL.example":                "Évil.example",
		"2001:DB8::1":                 "2001:db8::1",
		"":                            "",
		"already.lower-case.example1": "already.lower-case.example1",
	} {
		assert.Equal(t, want, LowerASCII(in), in)
	}
}

// TestASCIIHost: a host url.Parse gave (escapes decoded) is matched and
// sent a credential only when it holds no byte outside ASCII and no '%'.
func TestASCIIHost(t *testing.T) {
	for _, h := range []string{"api.example.com", "API.Example.COM", "xn--kojo-ci-die.example", "10.0.0.1", "2001:db8::1", "forgejo:3000", "*.example.com", ""} {
		assert.True(t, ASCIIHost(h), h)
	}
	for _, h := range []string{"evil.kojo-cİ.example", "evil.kojo-Ki.example", "localhoſt", "évil.example", "a%b.example", "fe80::1%en0", "evil .example"} {
		assert.False(t, ASCIIHost(h), h)
	}
}

// TestMatchHostTakesNoHostOutsideASCII: a host that holds a byte outside
// ASCII or a '%' matches no pattern, not even one written the same way.
func TestMatchHostTakesNoHostOutsideASCII(t *testing.T) {
	for _, tc := range []struct{ pattern, host string }{
		{"*.kojo-ci.example", NormalizeHost("evil.kojo-cİ.example")},
		{"*.kojo-ki.example", NormalizeHost("evil.kojo-Ki.example")},
		{"evil.kojo-cİ.example", "evil.kojo-cİ.example"},
		{"a%b.example", "a%b.example"},
	} {
		assert.False(t, MatchHost(tc.pattern, tc.host), "%s vs %s", tc.pattern, tc.host)
	}
	assert.True(t, MatchHost("*.kojo-ci.example", NormalizeHost("EVIL.KOJO-CI.EXAMPLE")))
}

// TestPrintable: each byte that is a control character, a space, outside
// ASCII or '%' is written as %XX, everything else as it is, so a host that
// holds the text %C4%B0 does not read like the one that holds U+0130.
func TestPrintable(t *testing.T) {
	for in, want := range map[string]string{
		"auth.example":              "auth.example",
		"auth.example\u2028":        "auth.example%E2%80%A8",
		"evil.kojo-c\u0130.example": "evil.kojo-c%C4%B0.example",
		"evil\u202e.example":        "evil%E2%80%AE.example",
		"\x07evil\n.example":        "%07evil%0A.example",
		"evil .example":             "evil%20.example",
		"del\x7f.example":           "del%7F.example",
		"a%b.example":               "a%25b.example",
		"evil.kojo-c%C4%B0.example": "evil.kojo-c%25C4%25B0.example",
		"\xff.example":              "%FF.example",
		"":                          "",
	} {
		assert.Equal(t, want, Printable(in), "%q", in)
	}
}
