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
}
