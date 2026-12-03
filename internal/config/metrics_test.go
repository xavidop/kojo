package config_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// metricsDoc is a valid kojo.yaml with extra keys in its server block.
func metricsDoc(server string) []byte {
	return []byte(`
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] }` + server + ` }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: fake }
dev: true
`)
}

func TestMetricsListen(t *testing.T) {
	none := func(string) (string, bool) { return "", false }

	b, err := config.Parse(metricsDoc(""), none)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:9090", b.Server.MetricsListen, "loopback by default, so a host install does not publish metrics")

	for _, ok := range []string{`, metrics_listen: ":9090"`, `, metrics_listen: "off"`,
		`, listen: "127.0.0.1:8080", metrics_listen: "10.0.0.5:8080"`} {
		_, err := config.Parse(metricsDoc(ok), none)
		assert.NoError(t, err, ok)
	}

	for doc, want := range map[string]string{
		`, metrics_listen: ":8080"`:                                  "uses the port of server.listen",
		`, listen: "0.0.0.0:7000", metrics_listen: "127.0.0.1:7000"`: "uses the port of server.listen",
		`, metrics_listen: "9090"`:                                   "not a host:port address",
	} {
		_, err := config.Parse(metricsDoc(doc), none)
		require.Error(t, err, doc)
		assert.Contains(t, err.Error(), want, doc)
	}
}
