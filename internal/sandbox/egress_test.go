package sandbox

import (
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEgressHost(t *testing.T) {
	for raw, want := range map[string]string{
		"https://github.com/acme/api.git":                "github.com",
		"https://GitLab.Example.com/group/p.git":         "gitlab.example.com",
		"https://ghes.example:443/o/r.git":               "ghes.example",
		"http://forgejo.kojo.internal/o/r.git":           "forgejo.kojo.internal",
		"http://forgejo.kojo.internal:80/o/r.git":        "forgejo.kojo.internal",
		"http://forgejo.kojo.internal:3000/o/r.git":      "forgejo.kojo.internal:3000",
		"https://gitlab.example:8443/api/v4":             "gitlab.example:8443",
		"https://user:secret@forge.example:8443/o/r.git": "forge.example:8443",
		"http://127.0.0.1:3000/o/r.git":                  "127.0.0.1:3000",
	} {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		assert.Equal(t, want, EgressHost(u), raw)
	}
}

// TestEgressHostFoldsASCIIOnly: Go's strings.ToLower maps U+0130 to i and
// the Kelvin sign (U+212A) to k, while net/http dials what IDNA makes of a
// host (U+0130 becomes i and U+0307, another name). An entry keeps every
// byte outside ASCII as it is, so it never equals an ASCII entry.
func TestEgressHostFoldsASCIIOnly(t *testing.T) {
	for raw, want := range map[string]string{
		"https://API.Example.COM/x":                "api.example.com",
		"https://API.Example.COM:8443/x":           "api.example.com:8443",
		"http://API.Example.COM:80/x":              "api.example.com",
		"https://[2001:DB8::1]/x":                  "2001:db8::1",
		"https://[2001:DB8::1]:8443/x":             "[2001:db8::1]:8443",
		"https://xn--kojo-ci-die.example/x":        "xn--kojo-ci-die.example",
		"https://EVIL.kojo-c%C4%B0.example/mcp":    "evil.kojo-cİ.example",
		"https://evil.kojo-cİ.example:8443/mcp":    "evil.kojo-cİ.example:8443",
		"https://evil.kojo-%E2%84%AAi.example/mcp": "evil.kojo-Ki.example",
		"https://evil.kojo-Ki.example:443/mcp":     "evil.kojo-Ki.example",
		"https://LOCALHO%C5%BFT/x":                 "localhoſt",
		"https://a%25b.example/x":                  "a%b.example",
	} {
		u, err := url.Parse(raw)
		require.NoError(t, err, raw)
		got := EgressHost(u)
		assert.Equal(t, want, got, raw)
		if strings.ContainsAny(raw, "%İK") && !strings.Contains(raw, "%25") {
			assert.True(t, strings.ContainsFunc(got, func(r rune) bool { return r >= 0x80 }), "%s gave the ASCII-only %q", raw, got)
		}
	}
}
