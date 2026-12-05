// Package chart_test renders the Helm chart with `helm template` and checks
// the objects it makes. It skips, saying so, when helm is not installed.
package chart_test

import (
	"bytes"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

const chartDir = "../../charts/kojo"

type object = map[string]any

// render runs helm template with the --set values given and returns the
// objects, or the error helm printed. An argument that starts with -- is
// passed to helm as it is (--api-versions=..., for example).
func render(t *testing.T, set ...string) ([]object, error) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed: the chart rendering tests did not run")
	}
	args := []string{"template", "kojo", chartDir, "--namespace", "kojo"}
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
	raw, ok := get(find(t, objs, "ConfigMap", "kojo-config"), "data", "kojo.yaml").(string)
	require.True(t, ok)
	var cfg map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(raw), &cfg))
	return cfg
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
