// Package chart_test renders the Helm chart with `helm template` and checks
// the objects it makes. It skips, saying so, when helm is not installed.
package chart_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
)

const chartDir = "../../charts/kojo"

type object = map[string]any

// render runs helm template with the --set values given and returns the
// objects, or the error helm printed. An argument that starts with -- is
// passed to helm as it is (--api-versions=..., for example).
func render(t *testing.T, set ...string) ([]object, error) {
	t.Helper()
	return renderChart(t, chartDir, set...)
}

// renderChart is render on the chart in dir.
func renderChart(t *testing.T, dir string, set ...string) ([]object, error) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed: the chart rendering tests did not run")
	}
	args := []string{"template", "kojo", dir, "--namespace", "kojo"}
	for _, s := range set {
		if strings.HasPrefix(s, "--") {
			args = append(args, s)
			continue
		}
		args = append(args, "--set", s)
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "helm", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, errors.New(stderr.String())
	}
	var out []object
	dec := yaml.NewDecoder(&stdout)
	for {
		var o object
		err := dec.Decode(&o)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		require.NoError(t, err)
		if o != nil {
			out = append(out, o)
		}
	}
}

func mustRender(t *testing.T, set ...string) []object {
	t.Helper()
	objs, err := render(t, set...)
	require.NoError(t, err)
	return objs
}

// find returns the object of that kind and name.
func find(t *testing.T, objs []object, kind, name string) object {
	t.Helper()
	for _, o := range objs {
		if o["kind"] == kind && get(o, "metadata", "name") == name {
			return o
		}
	}
	require.Failf(t, "not rendered", "%s %s", kind, name)
	return nil
}

func has(objs []object, kind, name string) bool {
	for _, o := range objs {
		if o["kind"] == kind && get(o, "metadata", "name") == name {
			return true
		}
	}
	return false
}

// get walks maps by key and lists by index ("0").
func get(v any, path ...string) any {
	for _, p := range path {
		switch c := v.(type) {
		case map[string]any:
			v = c[p]
		case []any:
			i := 0
			for _, r := range p {
				i = i*10 + int(r-'0')
			}
			if i >= len(c) {
				return nil
			}
			v = c[i]
		default:
			return nil
		}
	}
	return v
}

// kojoYAML is the kojo.yaml of the chart's ConfigMap, decoded.
func kojoYAML(t *testing.T, objs []object) map[string]any {
	t.Helper()
	var cfg map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(rawKojoYAML(t, objs)), &cfg))
	return cfg
}

// rawKojoYAML is the kojo.yaml of the chart's ConfigMap, as kōjō reads it.
func rawKojoYAML(t *testing.T, objs []object) string {
	t.Helper()
	raw, ok := get(find(t, objs, "ConfigMap", "kojo-config"), "data", "kojo.yaml").(string)
	require.True(t, ok)
	return raw
}

func container(t *testing.T, deploy object) map[string]any {
	t.Helper()
	c, ok := get(deploy, "spec", "template", "spec", "containers", "0").(map[string]any)
	require.True(t, ok)
	return c
}

func TestProxyReplicas(t *testing.T) {
	objs := mustRender(t)

	deploy := find(t, objs, "Deployment", "kojo-proxy")
	assert.Equal(t, 2, get(deploy, "spec", "replicas"), "two replicas by default")
	c := container(t, deploy)
	assert.Equal(t, "/readyz", get(c, "readinessProbe", "httpGet", "path"), "a replica is ready once kōjō has synced it")
	assert.Equal(t, "admin", get(c, "readinessProbe", "httpGet", "port"))
	assert.Equal(t, "/healthz", get(c, "livenessProbe", "httpGet", "path"))
	assert.Equal(t, "kojo-proxy-ca", get(deploy, "spec", "template", "spec", "volumes", "1", "secret", "secretName"),
		"every replica mounts the one CA Secret")
	assert.Equal(t, "/var/run/kojo/proxy-ca", get(c, "volumeMounts", "1", "mountPath"))
	assert.Equal(t, "kubernetes.io/hostname",
		get(deploy, "spec", "template", "spec", "affinity", "podAntiAffinity", "preferredDuringSchedulingIgnoredDuringExecution", "0", "podAffinityTerm", "topologyKey"),
		"replicas prefer different nodes")

	svc := find(t, objs, "Service", "kojo-proxy")
	ports, _ := get(svc, "spec", "ports").([]any)
	require.Len(t, ports, 1, "the sandboxes' Service has the proxy port only")
	assert.Equal(t, 3128, get(ports[0], "port"))

	admin := find(t, objs, "Service", "kojo-proxy-admin")
	assert.Equal(t, "None", get(admin, "spec", "clusterIP"), "headless: its name resolves to every replica")
	assert.Equal(t, true, get(admin, "spec", "publishNotReadyAddresses"), "a replica is found before it is ready")
	assert.Equal(t, 3129, get(admin, "spec", "ports", "0", "port"))
	assert.Equal(t, "proxy", get(admin, "spec", "selector", "app.kubernetes.io/component"))

	pdb := find(t, objs, "PodDisruptionBudget", "kojo-proxy")
	assert.Equal(t, 1, get(pdb, "spec", "minAvailable"))
	assert.Equal(t, "proxy", get(pdb, "spec", "selector", "matchLabels", "app.kubernetes.io/component"))

	proxy := get(kojoYAML(t, objs), "sandbox", "proxy")
	assert.Equal(t, "http://kojo-proxy-admin.kojo.svc:3129", get(proxy, "admin_url"))
	assert.Equal(t, "dns", get(proxy, "admin_discovery"))
	assert.Equal(t, "30s", get(proxy, "sync_timeout"))
	assert.Equal(t, "http://kojo-proxy.kojo.svc:3128", get(proxy, "advertise_url"))
	assert.Equal(t, "/var/run/kojo/proxy-ca/tls.crt", get(proxy, "ca_cert_file"), "a CA every replica reads")
	assert.Equal(t, "/var/run/kojo/proxy-ca/tls.key", get(proxy, "ca_key_file"))

	server := container(t, find(t, objs, "Deployment", "kojo"))
	var adminURL any
	for _, e := range server["env"].([]any) {
		if get(e, "name") == "KOJO_PROXY_ADMIN_URL" {
			adminURL = get(e, "value")
		}
	}
	assert.Equal(t, "http://kojo-proxy-admin.kojo.svc:3129", adminURL)

	test := find(t, objs, "Pod", "kojo-test")
	var probe any
	for _, c := range get(test, "spec", "containers").([]any) {
		if get(c, "name") == "proxy-readyz" {
			args := get(c, "args").([]any)
			probe = args[len(args)-1]
		}
	}
	assert.Equal(t, "http://kojo-proxy-admin:3129/readyz", probe, "helm test asks a replica whether it is ready")
}

func TestProxyReplicaValues(t *testing.T) {
	objs := mustRender(t, "proxy.replicaCount=3", "proxy.syncTimeout=1m", "proxy.ca.existingSecret=my-ca",
		"proxy.podAntiAffinity=hard", "proxy.pdb.maxUnavailable=1",
		"proxy.topologySpreadConstraints[0].maxSkew=1", "proxy.topologySpreadConstraints[0].topologyKey=topology.kubernetes.io/zone",
		"proxy.topologySpreadConstraints[0].whenUnsatisfiable=ScheduleAnyway")
	deploy := find(t, objs, "Deployment", "kojo-proxy")
	assert.Equal(t, 3, get(deploy, "spec", "replicas"), "more than one replica renders")
	spec := get(deploy, "spec", "template", "spec")
	assert.Equal(t, "my-ca", get(spec, "volumes", "1", "secret", "secretName"))
	assert.NotNil(t, get(spec, "affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution"))
	assert.Equal(t, "topology.kubernetes.io/zone", get(spec, "topologySpreadConstraints", "0", "topologyKey"))
	pdb := find(t, objs, "PodDisruptionBudget", "kojo-proxy")
	assert.Equal(t, 1, get(pdb, "spec", "maxUnavailable"))
	assert.Nil(t, get(pdb, "spec", "minAvailable"))
	assert.Equal(t, "1m", get(kojoYAML(t, objs), "sandbox", "proxy", "sync_timeout"))
	assert.False(t, has(objs, "Secret", "kojo-proxy-ca"), "an existing CA Secret is used, not generated")

	objs = mustRender(t, "proxy.podAntiAffinity=", "proxy.pdb.enabled=false")
	assert.Nil(t, get(find(t, objs, "Deployment", "kojo-proxy"), "spec", "template", "spec", "affinity"))
	assert.False(t, has(objs, "PodDisruptionBudget", "kojo-proxy"))

	objs = mustRender(t, "proxy.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchExpressions[0].key=pool",
		"proxy.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchExpressions[0].operator=Exists")
	spec = get(find(t, objs, "Deployment", "kojo-proxy"), "spec", "template", "spec")
	assert.NotNil(t, get(spec, "affinity", "nodeAffinity"), "proxy.affinity replaces the preset")
	assert.Nil(t, get(spec, "affinity", "podAntiAffinity"))

	_, err := render(t, "config.sandbox.proxy.admin_discovery=dns")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sandbox.proxy.admin_discovery", "the chart owns the proxy's keys")
	_, err = render(t, "proxy.syncTimeout=soon")
	require.Error(t, err, "the values schema checks the timeout")
}

func TestProxyNetworkPolicy(t *testing.T) {
	objs := mustRender(t, "networkPolicy.enabled=true")
	np := find(t, objs, "NetworkPolicy", "kojo-proxy")
	rules, _ := get(np, "spec", "ingress").([]any)
	require.Len(t, rules, 2)
	assert.Equal(t, 3128, get(rules[0], "ports", "0", "port"))
	assert.Equal(t, "true", get(rules[0], "from", "0", "podSelector", "matchLabels", "kojo.dev/sandbox"), "the proxy port from sandboxes only")
	assert.Equal(t, 3129, get(rules[1], "ports", "0", "port"))
	assert.Equal(t, "server", get(rules[1], "from", "0", "podSelector", "matchLabels", "app.kubernetes.io/component"), "the admin port from kōjō")
	assert.Equal(t, "test", get(rules[1], "from", "1", "podSelector", "matchLabels", "app.kubernetes.io/component"), "and the helm test pod")
}

// installNotes returns the NOTES of a client-side dry-run install, with the
// arguments of render.
func installNotes(t *testing.T, set ...string) string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed: the chart rendering tests did not run")
	}
	args := []string{"install", "kojo", chartDir, "--namespace", "kojo", "--dry-run=client"}
	for _, s := range set {
		if strings.HasPrefix(s, "--") {
			args = append(args, s)
			continue
		}
		args = append(args, "--set", s)
	}
	out, err := exec.CommandContext(t.Context(), "helm", args...).CombinedOutput()
	require.NoError(t, err, string(out))
	_, after, _ := strings.Cut(string(out), "NOTES:")
	return after
}

func TestProxyWarnings(t *testing.T) {
	assert.Contains(t, installNotes(t, "proxy.replicaCount=1"), "proxy.replicaCount is 1: while that kojo-proxy pod restarts")
	assert.NotContains(t, installNotes(t), "proxy.replicaCount", "two replicas, the default, need no warning")
}

// The key kōjō seals the logins of MCP servers with (secrets.key). A test
// looks at a generated key only through its length and its characters, and
// compares it without printing it: no assertion is given the value.

const generatedSecret = "kojo-generated"

var alphanumeric = regexp.MustCompile(`^[A-Za-z0-9]+$`)

// generatedKey returns KOJO_SECRETS_KEY of the generated Secret, decoded,
// and whether the Secret has one.
func generatedKey(t *testing.T, objs []object) (string, bool) {
	t.Helper()
	if !has(objs, "Secret", generatedSecret) {
		return "", false
	}
	v, ok := get(find(t, objs, "Secret", generatedSecret), "data", "KOJO_SECRETS_KEY").(string)
	if !ok {
		return "", false
	}
	key, err := base64.StdEncoding.DecodeString(v)
	require.NoError(t, err, "KOJO_SECRETS_KEY is base64")
	return string(key), true
}

// envOf maps the names of a container's env entries to the entries.
func envOf(c map[string]any) map[string]any {
	out := map[string]any{}
	list, _ := c["env"].([]any)
	for _, e := range list {
		if name, ok := get(e, "name").(string); ok {
			out[name] = e
		}
	}
	return out
}

// chartEnv is an environment for the chart's kojo.yaml: KOJO_SECRETS_KEY is
// key, unset when key is empty, and every other variable a placeholder.
func chartEnv(key string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		if name == "KOJO_SECRETS_KEY" {
			return key, key != ""
		}
		return "placeholder-0123456789abcdef0123456789abcdef", true
	}
}

// TestSecretsKeyIsGenerated: the chart makes the key once, in the generated
// Secret, the server's pods read it from there, and kojo.yaml names the
// variable in a form kōjō's loader takes.
func TestSecretsKeyIsGenerated(t *testing.T) {
	objs := mustRender(t)
	key, ok := generatedKey(t, objs)
	require.True(t, ok, "%s has KOJO_SECRETS_KEY", generatedSecret)
	assert.Equal(t, 64, len(key), "64 characters")
	assert.True(t, alphanumeric.MatchString(key), "letters and digits only")

	e, ok := envOf(container(t, find(t, objs, "Deployment", "kojo")))["KOJO_SECRETS_KEY"]
	require.True(t, ok, "the server's container has KOJO_SECRETS_KEY")
	assert.Equal(t, generatedSecret, get(e, "valueFrom", "secretKeyRef", "name"))
	assert.Equal(t, "KOJO_SECRETS_KEY", get(e, "valueFrom", "secretKeyRef", "key"))
	assert.True(t, get(e, "value") == nil, "from the Secret, never written into the pod spec")

	assert.True(t, get(kojoYAML(t, objs), "secrets", "key") == "${KOJO_SECRETS_KEY:-}", "kojo.yaml names the variable")
	b, err := config.Parse([]byte(rawKojoYAML(t, objs)), chartEnv(key))
	require.NoError(t, err, "kōjō's loader takes the rendered kojo.yaml with the generated key")
	assert.True(t, b.Secrets.Key == key, "secrets.key is the generated key")
	assert.Zero(t, len(b.Secrets.PreviousKeys), "no previous key")
}

// lookupExpr is how secret-generated.yaml reads the Secret of the running
// release. helm template has no cluster, so lookup finds nothing there:
// TestSecretsKeyIsKeptAcrossUpgrades puts a Secret in its place.
const lookupExpr = `(lookup "v1" "Secret" .Release.Namespace $name)`

// TestSecretsKeyIsKeptAcrossUpgrades: an upgrade keeps the key of the
// Secret it finds, as it keeps the session secret, since a new key would
// leave every stored login unreadable. The template takes the key from the
// Secret it looks up, in the lines the session secret uses; rendered with a
// Secret in the lookup's place, the chart keeps that Secret's key, and
// generates one beside the values it keeps when the Secret has none (a
// release installed before the chart had the key). Turned off while
// another generator stays on, it still keeps the key it finds there, so
// the upgrade does not delete it; it gives the pods none.
func TestSecretsKeyIsKeptAcrossUpgrades(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(chartDir, "templates", "secret-generated.yaml"))
	require.NoError(t, err)
	text := string(src)
	require.Equal(t, 1, strings.Count(text, "$current := "+lookupExpr+" | default dict"), "the Secret of the running release is looked up once")
	dataAt := strings.Index(text, `$data := get $current "data" | default dict`)
	require.GreaterOrEqual(t, dataAt, 0, "its data is $data")
	for _, k := range []string{"KOJO_SESSION_SECRET", "KOJO_SECRETS_KEY"} {
		line := regexp.MustCompile(`(?m)^  ` + k + `: \{\{ get \$data "` + k + `" \| default \(randAlphaNum 64 \| b64enc\) \| quote \}\}$`)
		at := line.FindStringIndex(text)
		require.NotNil(t, at, "%s is taken from $data before one is generated", k)
		assert.Greater(t, at[0], dataAt, "%s comes after the lookup", k)
	}

	b64 := base64.StdEncoding.EncodeToString
	const keptSession, keptKey = "fake-session-secret-of-the-running-release-0123456789", "fake-secrets-key-of-the-running-release-0123456789"
	for _, tc := range []struct {
		name    string
		data    string
		keepKey bool
		set     []string
	}{
		{"a release with the key", fmt.Sprintf(`"KOJO_SESSION_SECRET" %q "KOJO_SECRETS_KEY" %q`, b64([]byte(keptSession)), b64([]byte(keptKey))), true, nil},
		{"a release from before the key", fmt.Sprintf(`"KOJO_SESSION_SECRET" %q`, b64([]byte(keptSession))), false, nil},
		{"the generator turned off on a release with the key", fmt.Sprintf(`"KOJO_SESSION_SECRET" %q "KOJO_SECRETS_KEY" %q`, b64([]byte(keptSession)), b64([]byte(keptKey))), true,
			[]string{"secretsKey.generate=false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "kojo")
			require.NoError(t, os.CopyFS(dir, os.DirFS(chartDir)))
			running := `(dict "data" (dict ` + tc.data + `))`
			require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "secret-generated.yaml"),
				[]byte(strings.Replace(text, lookupExpr, running, 1)), 0o644))
			objs, err := renderChart(t, dir, tc.set...)
			require.NoError(t, err)

			session := get(find(t, objs, "Secret", generatedSecret), "data", "KOJO_SESSION_SECRET")
			assert.True(t, session == b64([]byte(keptSession)), "the session secret is kept")
			key, ok := generatedKey(t, objs)
			require.True(t, ok)
			if tc.keepKey {
				assert.True(t, key == keptKey, "the key is kept")
				_, given := envOf(container(t, find(t, objs, "Deployment", "kojo")))["KOJO_SECRETS_KEY"]
				assert.Equal(t, tc.set == nil, given, "the pods get the generated key only while the generator is on")
				return
			}
			assert.Equal(t, 64, len(key), "a key is generated")
			assert.True(t, alphanumeric.MatchString(key), "letters and digits only")
		})
	}
}

// TestSecretsKeyOff: with secretsKey.generate=false the chart makes no key
// and gives the server none, and kojo.yaml still names the variable with an
// empty default: kōjō starts without a key (no MCP server can be connected)
// or takes one brought through secrets.existingSecret.
func TestSecretsKeyOff(t *testing.T) {
	objs := mustRender(t, "secretsKey.generate=false")
	_, ok := generatedKey(t, objs)
	assert.False(t, ok, "no key is generated")
	assert.True(t, has(objs, "Secret", generatedSecret), "the other generated values stay")
	_, ok = envOf(container(t, find(t, objs, "Deployment", "kojo")))["KOJO_SECRETS_KEY"]
	assert.False(t, ok, "the chart sets no KOJO_SECRETS_KEY")

	raw := rawKojoYAML(t, objs)
	assert.True(t, get(kojoYAML(t, objs), "secrets", "key") == "${KOJO_SECRETS_KEY:-}", "kojo.yaml names the variable")
	b, err := config.Parse([]byte(raw), chartEnv(""))
	require.NoError(t, err, "kōjō starts without the variable")
	assert.Zero(t, len(b.Secrets.Key), "and without a key")
	const own = "fake-secrets-key-brought-with-existing-secret-0123456789"
	b, err = config.Parse([]byte(raw), chartEnv(own))
	require.NoError(t, err)
	assert.True(t, b.Secrets.Key == own, "a key from secrets.existingSecret is read")

	// Rendering without a cluster: nothing is generated at all.
	objs = mustRender(t, "--values="+chartDir+"/ci/render/bring-your-own-values.yaml")
	assert.False(t, has(objs, "Secret", generatedSecret), "bring-your-own generates nothing")

	_, err = render(t, "secretsKey.generat=false")
	require.Error(t, err, "the values schema refuses an unknown key")
}

// TestSecretsKeyHasOneSource: with the generator on, the server gets the
// generated key as an env entry, and Kubernetes takes an env entry over a
// variable of the same name that envFrom loads (secrets.existingSecret,
// secrets.create). A KOJO_SECRETS_KEY in secrets.create would so be ignored
// without a word: the render refuses it and says which value to change.
// With secretsKey.generate=false the same values render, and the server
// gets the key through envFrom alone.
func TestSecretsKeyHasOneSource(t *testing.T) {
	const created = "secrets.create.KOJO_SECRETS_KEY=fake-secrets-key-in-secrets-create-0123456789"
	_, err := render(t, created)
	require.Error(t, err, "a second key is refused")
	assert.Contains(t, err.Error(), "secrets.create holds KOJO_SECRETS_KEY while secretsKey.generate is true")
	assert.Contains(t, err.Error(), "set secretsKey.generate=false")
	assert.Contains(t, err.Error(), "remove KOJO_SECRETS_KEY from secrets.create")

	envFroms := func(c map[string]any) []any {
		var names []any
		list, _ := c["envFrom"].([]any)
		for _, f := range list {
			names = append(names, get(f, "secretRef", "name"))
		}
		return names
	}
	objs, err := render(t, created, "secretsKey.generate=false")
	require.NoError(t, err, "the same values render with the generator off")
	_, ok := generatedKey(t, objs)
	assert.False(t, ok, "no key is generated")
	c := container(t, find(t, objs, "Deployment", "kojo"))
	_, ok = envOf(c)["KOJO_SECRETS_KEY"]
	assert.False(t, ok, "no env entry hides the key of secrets.create")
	assert.Contains(t, envFroms(c), "kojo-secrets", "the server loads secrets.create")

	objs, err = render(t, "secrets.create.SOMETHING_ELSE=x")
	require.NoError(t, err, "secrets.create with other names renders beside the generator")
	assert.Contains(t, envFroms(container(t, find(t, objs, "Deployment", "kojo"))), "kojo-secrets")

	// secrets.existingSecret cannot be read at render time. What the docs
	// say of it: the server has both the generated key as an env entry and
	// the Secret through envFrom, so the env entry is the one it gets.
	objs = mustRender(t, "secrets.existingSecret=kojo-env")
	c = container(t, find(t, objs, "Deployment", "kojo"))
	e, ok := envOf(c)["KOJO_SECRETS_KEY"]
	require.True(t, ok, "the generated key is an env entry")
	assert.Equal(t, generatedSecret, get(e, "valueFrom", "secretKeyRef", "name"))
	assert.Contains(t, envFroms(c), "kojo-env")
}

// keptSecrets are the names of the Secrets of a render that carry
// helm.sh/resource-policy: keep, which helm uninstall leaves.
func keptSecrets(objs []object) []string {
	var names []string
	for _, o := range objs {
		if o["kind"] == "Secret" && get(o, "metadata", "annotations", "helm.sh/resource-policy") == "keep" {
			names = append(names, get(o, "metadata", "name").(string))
		}
	}
	return names
}

// TestGeneratedSecretOutlivesAnUninstall: <fullname>-generated carries
// helm.sh/resource-policy: keep in every render that has it, as the bundled
// Postgres's password Secret does, because the secrets key guards logins
// stored in a database that outlives the release. What the docs say of an
// uninstall, as far as a render shows it: the kept Secret holds every value
// the chart generates (not only the key), and the command the docs give
// deletes exactly the Secrets an uninstall keeps.
func TestGeneratedSecretOutlivesAnUninstall(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(chartDir, "ci", "*-values.yaml"))
	require.NoError(t, err)
	more, err := filepath.Glob(filepath.Join(chartDir, "ci", "render", "*-values.yaml"))
	require.NoError(t, err)
	renders := [][]string{nil, {"secretsKey.generate=false"}}
	for _, f := range append(files, more...) {
		renders = append(renders, []string{"--values=" + f}, []string{"--values=" + f, "secretsKey.generate=true"})
	}
	seen := 0
	for _, set := range renders {
		objs := mustRender(t, set...)
		if !has(objs, "Secret", generatedSecret) {
			continue
		}
		seen++
		assert.Equal(t, "keep", get(find(t, objs, "Secret", generatedSecret), "metadata", "annotations", "helm.sh/resource-policy"),
			"%v: helm uninstall keeps %s", set, generatedSecret)
	}
	assert.Greater(t, seen, 4, "renders with the generated Secret")

	objs := mustRender(t)
	data, _ := get(find(t, objs, "Secret", generatedSecret), "data").(map[string]any)
	var keys []string
	for k := range data {
		keys = append(keys, k)
	}
	assert.ElementsMatch(t, []string{"KOJO_SESSION_SECRET", "KOJO_BOOTSTRAP_TOKEN", "KOJO_PROXY_ADMIN_TOKEN", "KOJO_SECRETS_KEY"}, keys,
		"the kept Secret holds every generated value")

	kept := keptSecrets(objs)
	assert.ElementsMatch(t, []string{generatedSecret, "kojo-postgresql"}, kept, "what helm uninstall leaves")
	const command = "kubectl -n <namespace> delete secret <fullname>-generated <fullname>-postgresql"
	for _, doc := range []string{filepath.Join(chartDir, "README.md"), "../../site/src/pages/docs/deploy/helm.md"} {
		b, err := os.ReadFile(doc)
		require.NoError(t, err)
		assert.True(t, strings.Contains(string(b), "`"+command+"`"), "%s gives the command that removes what helm uninstall keeps", doc)
	}
	named := strings.Fields(strings.ReplaceAll(strings.TrimPrefix(command, "kubectl -n <namespace> delete secret "), "<fullname>", "kojo"))
	assert.ElementsMatch(t, kept, named, "the command deletes the Secrets an uninstall keeps")
}

// TestSecretsKeyGoesToTheServerOnly: of everything the chart renders, only
// the generated Secret holds the key and only the server's container reads
// it: not kojo-proxy, Postgres or the helm test pod, not a ConfigMap, and
// not the install notes.
func TestSecretsKeyGoesToTheServerOnly(t *testing.T) {
	for _, set := range [][]string{
		nil,
		{"--values=" + chartDir + "/ci/full-values.yaml", "networkPolicy.enabled=true", "agentSandbox.install=true"},
	} {
		objs := mustRender(t, set...)
		key, ok := generatedKey(t, objs)
		require.True(t, ok)
		encoded := base64.StdEncoding.EncodeToString([]byte(key))
		for _, o := range objs {
			if o["kind"] == "Secret" && get(o, "metadata", "name") == generatedSecret {
				continue
			}
			text, err := yaml.Marshal(o)
			require.NoError(t, err)
			carries := strings.Contains(string(text), key) || strings.Contains(string(text), encoded)
			assert.False(t, carries, "%s %v carries the key", o["kind"], get(o, "metadata", "name"))
		}
		var readers []string
		for name, spec := range podSpecs(objs) {
			for _, list := range []string{"initContainers", "containers"} {
				containers, _ := spec[list].([]any)
				for _, c := range containers {
					m, _ := c.(map[string]any)
					if _, ok := envOf(m)["KOJO_SECRETS_KEY"]; ok {
						readers = append(readers, fmt.Sprintf("%s %v", name, m["name"]))
					}
					froms, _ := m["envFrom"].([]any)
					for _, f := range froms {
						assert.NotEqual(t, generatedSecret, get(f, "secretRef", "name"), "%s %v loads the generated Secret whole", name, m["name"])
					}
				}
			}
			volumes, _ := spec["volumes"].([]any)
			for _, v := range volumes {
				assert.NotEqual(t, generatedSecret, get(v, "secret", "secretName"), "%s mounts the generated Secret", name)
			}
		}
		assert.Equal(t, []string{"Deployment/kojo kojo"}, readers)
	}

	manifest, notes := installDryRun(t)
	m := regexp.MustCompile(`(?m)^  KOJO_SECRETS_KEY: "([A-Za-z0-9+/=]+)"$`).FindStringSubmatch(manifest)
	require.NotNil(t, m, "the install generates the key")
	key, err := base64.StdEncoding.DecodeString(m[1])
	require.NoError(t, err)
	require.NotEmpty(t, notes)
	assert.False(t, strings.Contains(notes, string(key)) || strings.Contains(notes, m[1]), "the install notes carry the key")
}

// installDryRun returns the manifest and the notes of a client-side dry-run
// install. A failure shows helm's errors only: the manifest holds generated
// values.
func installDryRun(t *testing.T, set ...string) (manifest, notes string) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed: the chart rendering tests did not run")
	}
	args := []string{"install", "kojo", chartDir, "--namespace", "kojo", "--dry-run=client"}
	for _, s := range set {
		args = append(args, "--set", s)
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "helm", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	require.NoError(t, cmd.Run(), stderr.String())
	manifest, notes, _ = strings.Cut(stdout.String(), "NOTES:")
	return manifest, notes
}
