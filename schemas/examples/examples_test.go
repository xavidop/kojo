package examples_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store/memory"
	"github.com/xavidop/kojo/schemas/examples"
)

// minimal is the smallest kojo.yaml that validates. A section snippet is
// loaded as this file with the snippet's top-level keys in place of its own.
const minimal = `
server:
  public_url: https://kojo.example.com
  auth:
    tokens:
      - name: admin
        token: "${KOJO_ADMIN_TOKEN}"
database:
  url: "${DATABASE_URL}"
models:
  tiers:
    fast: { provider: anthropic, model: claude-haiku-5-5 }
    strong: { provider: anthropic, model: claude-opus-5-5 }
sandbox:
  driver: sbx
`

// env gives every variable an example references a value, so the examples
// load without an environment: a URL for the names that end in _URL, 64
// characters for the secrets key (at least 32 bytes), a string long enough
// to be an API token for the rest.
func env(name string) (string, bool) {
	switch {
	case strings.HasSuffix(name, "_URL"):
		return "https://" + strings.ToLower(strings.ReplaceAll(name, "_", "-")) + ".example.com", true
	case name == "KOJO_SECRETS_KEY":
		return strings.Repeat("0123456789abcdef", 4), true
	}
	return "value-of-" + name, true
}

// load runs a kojo.yaml through everything a start does to it before it
// connects anywhere: interpolation, strict decoding, defaults, validation,
// and the seeding of the day-2 objects into an empty store.
func load(t *testing.T, raw []byte) *config.Boot {
	t.Helper()
	boot, err := config.Parse(raw, env)
	require.NoError(t, err)
	m := config.NewManager(memory.New(), nil)
	require.NoError(t, m.Load(context.Background()))
	require.NoError(t, m.Seed(context.Background(), boot, nil))
	return boot
}

func TestMinimalLoads(t *testing.T) {
	load(t, []byte(minimal))
}

func TestDeploymentsLoad(t *testing.T) {
	list, err := examples.Deployments()
	require.NoError(t, err)
	var drivers []string
	for _, e := range list {
		t.Run(e.File, func(t *testing.T) {
			assert.NotEmpty(t, e.Title)
			boot := load(t, []byte(e.YAML))
			assert.False(t, boot.Dev, "a deployment example is not a development config")
			drivers = append(drivers, boot.Sandbox.Driver)
			assert.NotEmpty(t, secrets(t, e.YAML), "a complete example configures at least one secret")
		})
	}
	assert.ElementsMatch(t, []string{config.DriverSBX, config.DriverK8s}, drivers, "one complete example per production driver")
}

func TestSectionsLoad(t *testing.T) {
	sections, err := examples.Sections()
	require.NoError(t, err)
	for key, list := range sections {
		for _, e := range list {
			t.Run(e.File, func(t *testing.T) {
				var base, snippet map[string]any
				require.NoError(t, yaml.Unmarshal([]byte(minimal), &base))
				require.NoError(t, yaml.Unmarshal([]byte(e.YAML), &snippet))
				require.Contains(t, snippet, key, "the snippet sets the section its file is named after")
				for k, v := range snippet {
					base[k] = v
				}
				raw, err := yaml.Marshal(base)
				require.NoError(t, err)
				load(t, raw)
				secrets(t, e.YAML)
			})
		}
	}
}

// TestEverySectionHasAnExample fails when kojo.yaml gains a section and the
// reference page gets no example for it.
func TestEverySectionHasAnExample(t *testing.T) {
	sections, err := examples.Sections()
	require.NoError(t, err)
	want := map[string]bool{}
	boot := reflect.TypeOf(config.Boot{})
	for i := range boot.NumField() {
		f := boot.Field(i)
		if k := f.Type.Kind(); k != reflect.Struct && k != reflect.Map {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		want[name] = true
		assert.NotEmpty(t, sections[name], "kojo.yaml section %q has no example: add schemas/examples/sections/%s.yaml", name, name)
	}
	for key := range sections {
		assert.True(t, want[key], "sections/%s*.yaml is named after no section of kojo.yaml", key)
	}
}

var reference = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)

// secrets returns the paths of the secret values an example sets, and fails
// when one of them is written out instead of being a ${VAR} reference. What
// counts as a secret is what Boot.Redacted masks.
func secrets(t *testing.T, raw string) []string {
	t.Helper()
	var boot config.Boot
	dec := yaml.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.KnownFields(true)
	require.NoError(t, dec.Decode(&boot))
	generic := func(v any) any {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		var out any
		require.NoError(t, json.Unmarshal(b, &out))
		return out
	}
	var found []string
	var walk func(path string, plain, masked any)
	walk = func(path string, plain, masked any) {
		switch p := plain.(type) {
		case map[string]any:
			for k, v := range p {
				walk(path+"."+k, v, masked.(map[string]any)[k])
			}
		case []any:
			for i, v := range p {
				walk(fmt.Sprintf("%s[%d]", path, i), v, masked.([]any)[i])
			}
		default:
			if !reflect.DeepEqual(plain, masked) {
				found = append(found, strings.TrimPrefix(path, "."))
				assert.Regexp(t, reference, plain, "%s is a secret: an example must reference a variable", path)
			}
		}
	}
	walk("", generic(&boot), generic(boot.Redacted()))
	return found
}

func TestSecretsAreFound(t *testing.T) {
	found := secrets(t, minimal)
	assert.Equal(t, []string{"server.auth.tokens[0].token"}, found)
}
