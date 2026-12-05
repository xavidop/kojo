package sandbox

import (
	"net/url"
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
