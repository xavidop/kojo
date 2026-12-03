package config_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
)

// e2bDoc is a valid kojo.yaml around a sandbox block.
func e2bDoc(sandbox string) []byte {
	return []byte(`
server: { public_url: https://k.example, auth: { tokens: [{ name: ci, token: 0123456789abcdef0123 }] } }
database: { url: postgres://db/kojo }
models: { tiers: { fast: { provider: anthropic, model: a }, strong: { provider: anthropic, model: b } } }
sandbox: ` + sandbox + `
`)
}

func TestE2BConfig(t *testing.T) {
	env := func(name string) (string, bool) {
		v, ok := map[string]string{"E2B_API_KEY": "e2b_key_value_0123456789"}[name]
		return v, ok
	}
	const proxy = `proxy: { advertise_url: "http://203.0.113.7:3128" }`

	boot, err := config.Parse(e2bDoc(`{ driver: e2b, e2b: { api_key: "${E2B_API_KEY}", template: kojo-toolchain }, `+proxy+` }`), env)
	require.NoError(t, err)
	e := boot.Sandbox.E2B
	assert.Equal(t, "e2b_key_value_0123456789", e.APIKey)
	assert.Equal(t, "e2b.app", e.Domain)
	assert.Equal(t, "https://api.e2b.app", e.APIURL, "the control API is api.<domain>")
	assert.Equal(t, "kojo-toolchain", boot.Sandbox.Image, "on this driver the template is the image of kits that name none")
	assert.Equal(t, "embedded", boot.Sandbox.Proxy.Mode)

	t.Run("a self-hosted service", func(t *testing.T) {
		boot, err := config.Parse(e2bDoc(`{ driver: e2b, image: team/toolchain:v3, e2b: { api_key: k, domain: sandboxes.example.org,
			sandbox_url: "http://cubeproxy.internal:8080" }, `+proxy+` }`), env)
		require.NoError(t, err)
		assert.Equal(t, "https://api.sandboxes.example.org", boot.Sandbox.E2B.APIURL)
		assert.Equal(t, "http://cubeproxy.internal:8080", boot.Sandbox.E2B.SandboxURL)
		assert.Equal(t, "team/toolchain:v3", boot.Sandbox.Image, "sandbox.image names the template as well")
	})

	t.Run("the key is masked", func(t *testing.T) {
		raw, err := json.Marshal(boot.Redacted())
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "e2b_key_value_0123456789")
		assert.Equal(t, "e2b_key_value_0123456789", boot.Sandbox.E2B.APIKey, "the original is untouched")
	})

	t.Run("other drivers get no e2b defaults", func(t *testing.T) {
		boot, err := config.Parse(e2bDoc(`{ driver: sbx }`), env)
		require.NoError(t, err)
		assert.Equal(t, config.E2BDriver{}, boot.Sandbox.E2B)
		assert.Empty(t, boot.Sandbox.Image)
	})

	for name, tc := range map[string]struct{ sandbox, want string }{
		"no key":           {`{ driver: e2b, e2b: { template: t }, ` + proxy + ` }`, "sandbox.e2b.api_key is required"},
		"no template":      {`{ driver: e2b, e2b: { api_key: k }, ` + proxy + ` }`, "sandbox.e2b.template is required"},
		"no proxy address": {`{ driver: e2b, e2b: { api_key: k, template: t } }`, "sandbox.proxy.advertise_url is required with the e2b driver"},
		"api url":          {`{ driver: e2b, e2b: { api_key: k, template: t, api_url: api.example.com }, ` + proxy + ` }`, "sandbox.e2b.api_url"},
		"sandbox url":      {`{ driver: e2b, e2b: { api_key: k, template: t, sandbox_url: "ftp://x" }, ` + proxy + ` }`, "sandbox.e2b.sandbox_url"},
		"unknown key":      {`{ driver: e2b, e2b: { api_key: k, template: t, region: eu }, ` + proxy + ` }`, "region"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Parse(e2bDoc(tc.sandbox), env)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	t.Run("a remote proxy advertises its own address", func(t *testing.T) {
		_, err := config.Parse(e2bDoc(`{ driver: e2b, e2b: { api_key: k, template: t },
			proxy: { mode: remote, admin_url: "http://kojo-proxy:3129", admin_token: 0123456789abcdef0123 } }`), env)
		assert.NoError(t, err)
	})
}
