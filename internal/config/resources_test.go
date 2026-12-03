package config_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/sandbox"
)

func TestSandboxMaxResourcesAndUnschedulableTimeout(t *testing.T) {
	doc := func(sandbox string) string {
		return `
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: { driver: k8s, proxy: { mode: remote, admin_url: "http://kojo-proxy:3129", admin_token: 0123456789abcdef0123 }, ` + sandbox + ` }
`
	}

	b, err := config.Parse([]byte(doc(`k8s: { runtime_class: gvisor }`)), lookup(nil))
	require.NoError(t, err)
	assert.Equal(t, sandbox.Resources{}, b.Sandbox.MaxResources, "no cap unless one is set")
	assert.Zero(t, b.Sandbox.K8s.UnschedulableTimeout, "the driver's default applies")

	b, err = config.Parse([]byte(doc(`max_resources: { cpu: "1", memory: 2Gi, disk: 10Gi }, k8s: { unschedulable_timeout: 30s }`)), lookup(nil))
	require.NoError(t, err)
	assert.Equal(t, sandbox.Resources{CPU: "1", Memory: "2Gi", Disk: "10Gi"}, b.Sandbox.MaxResources)
	assert.Equal(t, 30*time.Second, b.Sandbox.K8s.UnschedulableTimeout.D())

	for name, tt := range map[string]struct{ sandbox, want string }{
		"a cpu that is not a quantity":  {`max_resources: { cpu: lots }`, `sandbox.max_resources: cpu "lots"`},
		"a memory of zero":              {`max_resources: { memory: "0" }`, `sandbox.max_resources: memory "0": must be more than zero`},
		"a disk that is not a quantity": {`max_resources: { disk: 20GB }`, `sandbox.max_resources: disk "20GB"`},
		"an unknown key":                {`max_resources: { cpus: "2" }`, "cpus"},
		"a negative timeout":            {`k8s: { unschedulable_timeout: -1m }`, "unschedulable_timeout cannot be negative"},
	} {
		_, err := config.Parse([]byte(doc(tt.sandbox)), lookup(nil))
		assert.ErrorContains(t, err, tt.want, name)
	}
}
