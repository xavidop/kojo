package config_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// A campaign update holds a connection while it uses another, so a pool of
// one connection would hang it.
func TestDatabaseMaxConns(t *testing.T) {
	none := func(string) (string, bool) { return "", false }
	doc := func(database string) []byte {
		return []byte(`
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo` + database + ` }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: fake }
dev: true
`)
	}
	for _, ok := range []string{"", ", max_conns: 0", ", max_conns: 2", ", max_conns: 20"} {
		_, err := config.Parse(doc(ok), none)
		assert.NoError(t, err, ok)
	}
	for _, bad := range []string{", max_conns: 1", ", max_conns: -3"} {
		_, err := config.Parse(doc(bad), none)
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "use 0 for the default, or at least 2", bad)
	}
}
