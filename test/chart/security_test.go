package chart_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
)

// The security properties of what the chart renders: sandbox pods reach
// kojo-proxy's proxy port and nothing else, the chart's own pods do not
// escalate, and kōjō's ServiceAccount holds only what the k8s driver uses.

// sandboxEgressNP is the NetworkPolicy that locks the sandbox pods down.
func sandboxEgressNP(t *testing.T, objs []object) object {
	t.Helper()
	np := find(t, objs, "NetworkPolicy", "kojo-sandbox-egress")
	assert.Equal(t, "sandbox-egress", get(np, "metadata", "labels", "app.kubernetes.io/component"),
		"the driver finds the policy by this label to report egress as enforced")
	assert.Equal(t, map[string]any{"kojo.dev/sandbox": "true"}, get(np, "spec", "podSelector", "matchLabels"),
		"the policy selects the label every sandbox pod carries")
	assert.ElementsMatch(t, []any{"Ingress", "Egress"}, get(np, "spec", "policyTypes"))
	return np
}

func TestSandboxEgressOnlyToTheProxy(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  []string
	}{
		{"defaults", nil},
		{"a named namespace", []string{"sandbox.namespace=team-sandboxes"}},
		{"with Cilium", []string{"networkPolicy.cilium.enabled=true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			np := sandboxEgressNP(t, mustRender(t, tc.set...))

			ingress, ok := get(np, "spec", "ingress").([]any)
			assert.True(t, ok && len(ingress) == 0, "no peer may open a connection to a sandbox, got %v", get(np, "spec", "ingress"))

			rules, _ := get(np, "spec", "egress").([]any)
			require.NotEmpty(t, rules)
			proxy := 0
			for i, r := range rules {
				to, _ := get(r, "to").([]any)
				ports, _ := get(r, "ports").([]any)
				// A rule without peers or without ports allows every
				// destination or every port.
				require.NotEmpty(t, to, "egress rule %d names no peer: it allows every destination", i)
				require.NotEmpty(t, ports, "egress rule %d names no port: it allows every port", i)
				for _, peer := range to {
					assert.Nil(t, get(peer, "ipBlock"), "egress rule %d opens an address range: %v", i, peer)
				}
				for _, p := range ports {
					assert.NotEqual(t, 3129, get(p, "port"), "the proxy's admin port must stay out of a sandbox's reach")
				}
				if get(r, "to", "0", "podSelector", "matchLabels", "app.kubernetes.io/component") == "proxy" {
					proxy++
					assert.Equal(t, "kojo", get(r, "to", "0", "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"),
						"the proxy pods of the release's namespace")
					assert.Equal(t, []any{map[string]any{"port": 3128, "protocol": "TCP"}}, ports, "the proxy port only")
					continue
				}
				for _, p := range ports {
					assert.Equal(t, 53, get(p, "port"), "besides the proxy, only DNS: rule %d", i)
				}
				assert.Equal(t, "kube-dns", get(r, "to", "0", "podSelector", "matchLabels", "k8s-app"), "DNS to the cluster's DNS pods only")
			}
			assert.Equal(t, 1, proxy, "one rule for kojo-proxy")
		})
	}
}

// ports53 returns the egress rules of a NetworkPolicy or CiliumNetworkPolicy
// that open port 53.
func ports53(o object) int {
	n := 0
	rules, _ := get(o, "spec", "egress").([]any)
	for _, r := range rules {
		for _, ports := range []any{get(r, "ports"), get(r, "toPorts", "0", "ports")} {
			list, _ := ports.([]any)
			for _, p := range list {
				if port := get(p, "port"); port == 53 || port == "53" {
					n++
				}
			}
		}
	}
	return n
}

// Sandboxes reach kojo-proxy by address (the k8s driver resolves its name),
// so by default they get no DNS: the cluster's resolver forwards any name it
// is asked for, which would let a sandbox send data to any domain's name
// servers. With Cilium, DNS turned on is the CiliumNetworkPolicy's alone: a
// NetworkPolicy rule for port 53 has no L7 part, and Cilium then lets every
// name through whatever networkPolicy.cilium.dnsPatterns says.
func TestSandboxDNS(t *testing.T) {
	objs := mustRender(t, "networkPolicy.cilium.enabled=true")
	assert.Zero(t, ports53(sandboxEgressNP(t, objs)), "no DNS by default")
	assert.Zero(t, ports53(find(t, objs, "CiliumNetworkPolicy", "kojo-sandbox-egress")), "no DNS by default")

	objs = mustRender(t, "networkPolicy.sandboxEgress.dns.enabled=true")
	assert.Equal(t, 2, ports53(sandboxEgressNP(t, objs)), "DNS over UDP and TCP when asked for")

	objs = mustRender(t, "networkPolicy.sandboxEgress.dns.enabled=true", "networkPolicy.cilium.enabled=true",
		"networkPolicy.cilium.dnsPatterns={*.*.svc.cluster.local}")
	assert.Zero(t, ports53(sandboxEgressNP(t, objs)), "with Cilium, the NetworkPolicy leaves DNS to the CiliumNetworkPolicy")
	cnp := find(t, objs, "CiliumNetworkPolicy", "kojo-sandbox-egress")
	assert.Equal(t, 1, ports53(cnp))
	assert.Equal(t, []any{map[string]any{"matchPattern": "*.*.svc.cluster.local"}}, get(cnp, "spec", "egress", "1", "toPorts", "0", "rules", "dns"))
}

func TestSandboxEgressCiliumPolicy(t *testing.T) {
	objs := mustRender(t, "networkPolicy.cilium.enabled=true")
	cnp := find(t, objs, "CiliumNetworkPolicy", "kojo-sandbox-egress")
	assert.Equal(t, "sandbox-egress", get(cnp, "metadata", "labels", "app.kubernetes.io/component"))
	assert.Equal(t, map[string]any{"kojo.dev/sandbox": "true"}, get(cnp, "spec", "endpointSelector", "matchLabels"))
	assert.Equal(t, []any{map[string]any{}}, get(cnp, "spec", "ingress"), "an empty ingress rule: default deny")

	rules, _ := get(cnp, "spec", "egress").([]any)
	require.NotEmpty(t, rules)
	for i, r := range rules {
		rule, _ := r.(map[string]any)
		for key := range rule {
			// toEntities, toCIDR, toCIDRSet, toFQDNs, toServices and
			// toGroups would all open something besides two sets of pods.
			assert.Contains(t, []string{"toEndpoints", "toPorts"}, key, "egress rule %d uses %s", i, key)
		}
		require.NotEmpty(t, get(r, "toEndpoints"), "egress rule %d selects no endpoint", i)
		require.NotEmpty(t, get(r, "toPorts"), "egress rule %d names no port", i)
		port := get(r, "toPorts", "0", "ports", "0", "port")
		switch port {
		case "3128":
			assert.Equal(t, "proxy", get(r, "toEndpoints", "0", "matchLabels", "app.kubernetes.io/component"))
		case "53":
			assert.NotNil(t, get(r, "toPorts", "0", "rules", "dns"), "DNS goes through Cilium's DNS proxy")
		default:
			assert.Failf(t, "unexpected port", "egress rule %d opens port %v", i, port)
		}
	}
}

func TestProxyAndDatabaseOnlyForKojo(t *testing.T) {
	objs := mustRender(t, "networkPolicy.enabled=true")

	pg := find(t, objs, "NetworkPolicy", "kojo-postgresql")
	rules, _ := get(pg, "spec", "ingress").([]any)
	require.Len(t, rules, 1)
	from, _ := get(rules[0], "from").([]any)
	require.Len(t, from, 1, "Postgres from kōjō only")
	assert.Equal(t, "server", get(from[0], "podSelector", "matchLabels", "app.kubernetes.io/component"))
	assert.Equal(t, []any{}, get(pg, "spec", "egress"))

	// The proxy's ingress is in TestProxyNetworkPolicy; here, that no rule of
	// it lets a sandbox at the admin port.
	np := find(t, objs, "NetworkPolicy", "kojo-proxy")
	for _, r := range get(np, "spec", "ingress").([]any) {
		if get(r, "ports", "0", "port") != 3129 {
			continue
		}
		for _, peer := range get(r, "from").([]any) {
			assert.Nil(t, get(peer, "podSelector", "matchLabels", "kojo.dev/sandbox"), "a sandbox at the admin port")
			assert.Nil(t, get(peer, "namespaceSelector"), "the admin port from another namespace")
		}
	}
}

// The metrics port is unauthenticated, so with the network policies on it is
// open to the peers networkPolicy.metricsFrom names and to nothing else. A
// rule with no `from` would let every pod in the cluster read it.
func TestMetricsOnlyFromTheNamedPeers(t *testing.T) {
	metricsRules := func(objs []object) []any {
		var out []any
		for _, r := range get(find(t, objs, "NetworkPolicy", "kojo"), "spec", "ingress").([]any) {
			for _, p := range get(r, "ports").([]any) {
				if get(p, "port") == 9090 {
					out = append(out, r)
				}
			}
		}
		return out
	}

	closed := metricsRules(mustRender(t, "networkPolicy.enabled=true"))
	assert.Empty(t, closed, "no metricsFrom: no pod reaches the metrics port")

	named := metricsRules(mustRender(t, "networkPolicy.enabled=true",
		"networkPolicy.metricsFrom[0].namespaceSelector.matchLabels.kubernetes\\.io/metadata\\.name=monitoring"))
	require.Len(t, named, 1)
	from, _ := get(named[0], "from").([]any)
	require.Len(t, from, 1, "the named peer only")
	assert.Equal(t, "monitoring", get(from[0], "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"))
}

// kōjō is told whether the chart's NetworkPolicies are on, so `kojo doctor`
// can warn that Postgres, the proxy's admin port and the metrics port are
// open to every pod when they are not.
func TestKojoKnowsWhetherNetworkPoliciesAreOn(t *testing.T) {
	assert.Equal(t, false, get(kojoYAML(t, mustRender(t)), "server", "network_policy"), "off by default")
	assert.Equal(t, true, get(kojoYAML(t, mustRender(t, "networkPolicy.enabled=true")), "server", "network_policy"))
	_, err := render(t, "config.server.network_policy=true")
	require.Error(t, err, "the chart owns the key")
	assert.Contains(t, err.Error(), "server.network_policy")
}

// kojo-proxy holds the CA's key and the sandboxes' credentials while a
// request is in flight; it has no use for kōjō's own. Its pods get a
// kojo.yaml with sandbox.proxy alone and the admin token, not the database
// URL, the session secret, the bootstrap token or the user's Secrets.
func TestProxyGetsNoneOfKojosSecrets(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  []string
	}{
		{"bundled Postgres", []string{"secrets.create.ANTHROPIC_API_KEY=sk-test", "secrets.existingSecret=my-secrets",
			"extraEnvFrom[0].secretRef.name=more-secrets", "extraEnv[0].name=SERVER_ONLY", "extraEnv[0].value=x",
			"proxy.extraEnv[0].name=HTTPS_PROXY", "proxy.extraEnv[0].value=http://corp-proxy:3128"}},
		{"external database", []string{"postgresql.enabled=false", "database.externalUrl=postgres://u:p@db/kojo"}},
		{"database Secret", []string{"postgresql.enabled=false", "database.existingSecret=db", "database.existingSecretKey=url"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := mustRender(t, tc.set...)
			deploy := find(t, objs, "Deployment", "kojo-proxy")
			c := container(t, deploy)
			assert.Nil(t, c["envFrom"], "no Secret is loaded whole")

			var names []string
			for _, e := range c["env"].([]any) {
				names = append(names, get(e, "name").(string))
				if ref := get(e, "valueFrom", "secretKeyRef"); ref != nil {
					assert.Equal(t, "KOJO_PROXY_ADMIN_TOKEN", get(e, "name"), "the admin token is the one secret: %v", e)
				}
			}
			for _, secret := range []string{"DATABASE_URL", "KOJO_POSTGRES_PASSWORD", "KOJO_SESSION_SECRET", "KOJO_BOOTSTRAP_TOKEN", "KOJO_SECRETS_KEY", "SERVER_ONLY"} {
				assert.NotContains(t, names, secret)
			}
			assert.Contains(t, names, "KOJO_PROXY_ADMIN_TOKEN")
			if strings.Contains(strings.Join(tc.set, " "), "proxy.extraEnv") {
				assert.Contains(t, names, "HTTPS_PROXY", "proxy.extraEnv still reaches the proxy")
			}

			// Its kojo.yaml: the proxy's section, which `kojo proxy` loads
			// with the admin token and nothing else in the environment.
			var cm string
			for _, v := range get(deploy, "spec", "template", "spec", "volumes").([]any) {
				if get(v, "name") == "config" {
					cm, _ = get(v, "configMap", "name").(string)
				}
			}
			require.Equal(t, "kojo-proxy-config", cm)
			raw := get(find(t, objs, "ConfigMap", cm), "data", "kojo.yaml").(string)
			var doc map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(raw), &doc))
			assert.Len(t, doc, 1, "sandbox only: %v", doc)
			assert.Len(t, get(doc, "sandbox").(map[string]any), 1, "sandbox.proxy only")
			_, ok := doc["secrets"]
			assert.False(t, ok, "no secrets section: the proxy seals nothing")
			b, err := config.ParseProxy([]byte(raw), func(k string) (string, bool) {
				return "0123456789abcdef0123", k == "KOJO_PROXY_ADMIN_TOKEN"
			})
			require.NoError(t, err)
			assert.Equal(t, "remote", b.Sandbox.Proxy.Mode)
			assert.Equal(t, "http://kojo-proxy.kojo.svc:3128", b.Sandbox.Proxy.AdvertiseURL)
			assert.Equal(t, "/var/run/kojo/proxy-ca/tls.crt", b.Sandbox.Proxy.CACertFile)
			assert.Empty(t, b.Sandbox.Proxy.AdminURL, "the proxy is not told where its own replicas are")
		})
	}
}

// proxyConfig is the sandbox.proxy section kojo-proxy loads, read with the
// loader `kojo proxy` uses.
func proxyConfig(t *testing.T, objs []object) config.ProxySettings {
	t.Helper()
	raw := get(find(t, objs, "ConfigMap", "kojo-proxy-config"), "data", "kojo.yaml").(string)
	b, err := config.ParseProxy([]byte(raw), func(string) (string, bool) { return "0123456789abcdef0123", true })
	require.NoError(t, err, raw)
	return b.Sandbox.Proxy
}

// TestProxyPrivateHosts: proxy.privateHosts names the hosts that may resolve
// to private addresses, so a forge in the cluster is reachable without
// opening private addresses to every allowlisted host (proxy.allowPrivate).
func TestProxyPrivateHosts(t *testing.T) {
	p := proxyConfig(t, mustRender(t))
	assert.Empty(t, p.PrivateHosts)
	assert.False(t, p.AllowPrivate)

	objs := mustRender(t, "proxy.privateHosts={forgejo.kojo.svc,*.corp.internal}")
	assert.Equal(t, []string{"forgejo.kojo.svc", "*.corp.internal"}, proxyConfig(t, objs).PrivateHosts)
	assert.Equal(t, []any{"forgejo.kojo.svc", "*.corp.internal"}, get(kojoYAML(t, objs), "sandbox", "proxy", "private_hosts"))

	_, err := render(t, "config.sandbox.proxy.private_hosts={forgejo}")
	require.Error(t, err, "the chart owns the key")
	assert.Contains(t, err.Error(), "sandbox.proxy.private_hosts")
	_, err = render(t, "proxy.privateHosts={https://forgejo}")
	require.Error(t, err, "the values schema takes hostnames and *.domain patterns")

	// The kind dev stack names its Forgejo, not every private address.
	objs = mustRender(t, "--values="+chartDir+"/ci/render/dev-kind-values.yaml")
	p = proxyConfig(t, objs)
	assert.False(t, p.AllowPrivate, "the dev stack does not open every private address")
	forgejo, err := url.Parse(get(kojoYAML(t, objs), "forges", "forgejo", "base_url").(string))
	require.NoError(t, err)
	assert.Equal(t, []string{forgejo.Hostname()}, p.PrivateHosts, "the host sandboxes clone from")
}

// TestProxyConnectionLimits: the proxy pods enforce the per-sandbox
// connection cap and the idle timeout, and they read only the file the chart
// renders for them, so both are chart values, rendered into both files.
func TestProxyConnectionLimits(t *testing.T) {
	objs := mustRender(t)
	p := proxyConfig(t, objs)
	assert.Equal(t, 64, p.MaxConnsPerSandbox)
	assert.Equal(t, 5*time.Minute, p.IdleTimeout.D())

	objs = mustRender(t, "proxy.maxConnsPerSandbox=16", "proxy.idleTimeout=90s")
	p = proxyConfig(t, objs)
	assert.Equal(t, 16, p.MaxConnsPerSandbox)
	assert.Equal(t, 90*time.Second, p.IdleTimeout.D())
	assert.EqualValues(t, 16, get(kojoYAML(t, objs), "sandbox", "proxy", "max_conns_per_sandbox"))
	assert.Equal(t, "90s", get(kojoYAML(t, objs), "sandbox", "proxy", "idle_timeout"))

	_, err := render(t, "config.sandbox.proxy.max_conns_per_sandbox=1000")
	require.Error(t, err, "the chart owns the key")
	assert.Contains(t, err.Error(), "sandbox.proxy.max_conns_per_sandbox")
	for _, bad := range []string{"proxy.maxConnsPerSandbox=0", "proxy.idleTimeout=forever"} {
		_, err = render(t, bad)
		require.Error(t, err, bad)
	}
}

// podSpecs returns the pod spec of every workload and pod the chart renders,
// by kind/name.
func podSpecs(objs []object) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, o := range objs {
		var spec any
		switch o["kind"] {
		case "Deployment", "StatefulSet", "DaemonSet", "Job":
			spec = get(o, "spec", "template", "spec")
		case "Pod":
			spec = get(o, "spec")
		}
		if s, ok := spec.(map[string]any); ok {
			out[fmt.Sprintf("%s/%s", o["kind"], get(o, "metadata", "name"))] = s
		}
	}
	return out
}

func TestChartPodsDoNotEscalate(t *testing.T) {
	objs := mustRender(t, "networkPolicy.enabled=true")
	pods := podSpecs(objs)
	require.NotEmpty(t, pods)
	for name, spec := range pods {
		for _, key := range []string{"hostNetwork", "hostPID", "hostIPC"} {
			assert.NotEqual(t, true, spec[key], "%s sets %s", name, key)
		}
		volumes, _ := spec["volumes"].([]any)
		for _, v := range volumes {
			assert.Nil(t, get(v, "hostPath"), "%s mounts a hostPath", name)
		}
		var containers []any
		for _, key := range []string{"initContainers", "containers"} {
			list, _ := spec[key].([]any)
			containers = append(containers, list...)
		}
		for _, c := range containers {
			cname := fmt.Sprintf("%s %v", name, get(c, "name"))
			assert.NotEqual(t, true, get(c, "securityContext", "privileged"), "%s is privileged", cname)
			assert.Equal(t, false, get(c, "securityContext", "allowPrivilegeEscalation"), "%s may escalate", cname)
			assert.Equal(t, []any{"ALL"}, get(c, "securityContext", "capabilities", "drop"), "%s keeps capabilities", cname)
			assert.Nil(t, get(c, "securityContext", "capabilities", "add"), "%s adds capabilities", cname)
		}
	}
}

// TestKojoRBACIsNarrow pins what kōjō's ServiceAccount may do, so that
// widening it is a visible change. Reading Secrets, creating pods directly
// or minting tokens would each give a compromised kōjō more than the k8s
// driver needs.
func TestKojoRBACIsNarrow(t *testing.T) {
	objs := mustRender(t)
	role := find(t, objs, "Role", "kojo-sandbox")
	assert.Equal(t, "kojo-sandboxes", get(role, "metadata", "namespace"), "kōjō's permissions are in the sandbox namespace")
	assert.Equal(t, "kojo-sandboxes", get(find(t, objs, "RoleBinding", "kojo-sandbox"), "metadata", "namespace"))
	for _, o := range objs {
		if o["kind"] != "Role" || get(o, "metadata", "namespace") != "kojo" {
			continue
		}
		for _, r := range get(o, "rules").([]any) {
			assert.NotContains(t, get(r, "resources"), "pods/exec",
				"Role %v lets kōjō run commands in the pods of its own namespace: its own, kojo-proxy's, Postgres", get(o, "metadata", "name"))
		}
	}
	type grant struct{ group, resource string }
	allowed := map[grant][]string{}
	for _, r := range get(role, "rules").([]any) {
		for _, g := range get(r, "apiGroups").([]any) {
			for _, res := range get(r, "resources").([]any) {
				for _, v := range get(r, "verbs").([]any) {
					assert.NotEqual(t, "*", v, "a wildcard verb")
					allowed[grant{g.(string), res.(string)}] = append(allowed[grant{g.(string), res.(string)}], v.(string))
				}
				assert.NotEqual(t, "*", res, "a wildcard resource")
			}
			assert.NotEqual(t, "*", g, "a wildcard API group")
		}
	}
	for _, forbidden := range []grant{
		{"", "secrets"}, {"", "serviceaccounts"}, {"", "serviceaccounts/token"}, {"", "nodes"},
		{"", "pods/attach"}, {"", "pods/portforward"}, {"", "pods/ephemeralcontainers"},
		{"rbac.authorization.k8s.io", "roles"}, {"rbac.authorization.k8s.io", "rolebindings"},
		{"networking.k8s.io", "networkpolicies"}, {"cilium.io", "ciliumnetworkpolicies"},
	} {
		for _, v := range allowed[forbidden] {
			assert.Contains(t, []string{"get", "list", "watch"}, v, "kōjō may %s %s", v, forbidden.resource)
			assert.NotEqual(t, "secrets", forbidden.resource, "kōjō may read Secrets")
		}
	}
	assert.NotContains(t, allowed[grant{"", "pods"}], "create", "kōjō creates sandbox pods through Agent Sandbox, not directly")
	// Exactly what internal/sandbox/k8s calls. No watch: the driver polls.
	// No pod deletes, logs, events or volume claims: the controller owns the
	// pods and their workspace volumes.
	writeAll := []string{"get", "list", "create", "update", "patch", "delete"}
	assert.Equal(t, map[grant][]string{
		{"agents.x-k8s.io", "sandboxes"}:                   {"get"},
		{"extensions.agents.x-k8s.io", "sandboxtemplates"}: writeAll,
		{"extensions.agents.x-k8s.io", "sandboxwarmpools"}: writeAll,
		{"extensions.agents.x-k8s.io", "sandboxclaims"}:    {"get", "list", "create", "patch", "delete"},
		{"", "pods"}:                             {"get", "list"},
		{"", "pods/exec"}:                        {"get", "create"},
		{"", "configmaps"}:                       {"get", "create", "update"},
		{"networking.k8s.io", "networkpolicies"}: {"list"},
		{"cilium.io", "ciliumnetworkpolicies"}:   {"list"},
	}, allowed, "the Role grants what the driver uses and nothing else")

	cr := find(t, objs, "ClusterRole", "kojo-kojo-runtimeclasses")
	assert.Equal(t, []any{map[string]any{
		"apiGroups": []any{"node.k8s.io"}, "resources": []any{"runtimeclasses"}, "verbs": []any{"get", "list", "watch"},
	}}, get(cr, "rules"), "cluster-wide, kōjō only reads RuntimeClasses")
}

// namespacesOf lists the namespaces the chart renders kind/name in.
func namespacesOf(objs []object, kind, name string) []any {
	var out []any
	for _, o := range objs {
		if o["kind"] == kind && get(o, "metadata", "name") == name {
			out = append(out, get(o, "metadata", "namespace"))
		}
	}
	return out
}

// TestSandboxesHaveANamespaceOfTheirOwn: kōjō runs commands in sandbox pods
// and writes ConfigMaps where they run. In the release namespace that would
// reach kōjō's own pods, kojo-proxy's and Postgres's.
func TestSandboxesHaveANamespaceOfTheirOwn(t *testing.T) {
	objs := mustRender(t)
	ns := find(t, objs, "Namespace", "kojo-sandboxes")
	assert.Equal(t, "privileged", get(ns, "metadata", "labels", "pod-security.kubernetes.io/enforce"),
		"on Kata, the default runtime, a kit that needs Docker runs a privileged container in its own VM")
	assert.Equal(t, "latest", get(ns, "metadata", "labels", "pod-security.kubernetes.io/enforce-version"))
	assert.Equal(t, "kojo-sandboxes", get(kojoYAML(t, objs), "sandbox", "k8s", "namespace"), "the driver is told")
	assert.Equal(t, []any{"kojo-sandboxes"}, namespacesOf(objs, "Role", "kojo-sandbox"))
	assert.Equal(t, []any{"kojo-sandboxes"}, namespacesOf(objs, "LimitRange", "kojo-sandbox"))

	for _, tc := range []struct {
		set   []string
		level string
	}{
		{[]string{"sandbox.runtimeClassName=gvisor"}, "baseline"},
		{[]string{"sandbox.runtimeClassName=kata-qemu"}, "privileged"},
		{[]string{"sandbox.runtimeClassName=gvisor", "sandbox.podSecurity=privileged"}, "privileged"},
		{[]string{"sandbox.runtimeClassName=kata", "sandbox.podSecurity=baseline"}, "baseline"},
	} {
		ns := find(t, mustRender(t, tc.set...), "Namespace", "kojo-sandboxes")
		assert.Equal(t, tc.level, get(ns, "metadata", "labels", "pod-security.kubernetes.io/enforce"), "%v", tc.set)
	}
	_, err := render(t, "sandbox.podSecurity=restricted")
	require.Error(t, err, "restricted needs runAsNonRoot, which the workspace's init container and root kit images cannot meet")

	// A namespace someone else made and labels: the chart puts its own
	// objects there and leaves the namespace alone.
	objs = mustRender(t, "sandbox.namespace=team-sandboxes")
	for _, o := range objs {
		assert.NotEqual(t, "Namespace", o["kind"], "the chart creates no namespace it was given")
	}
	assert.Equal(t, []any{"team-sandboxes"}, namespacesOf(objs, "Role", "kojo-sandbox"))
	assert.Equal(t, "team-sandboxes", get(kojoYAML(t, objs), "sandbox", "k8s", "namespace"))

	_, err = render(t, "sandbox.namespace=kojo")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the release namespace")
}

// TestSandboxLimitRange: a container that names no resources (the
// workspace's init container, a repository's kit without resources) gets
// requests and limits instead of running unbounded.
func TestSandboxLimitRange(t *testing.T) {
	lr := find(t, mustRender(t), "LimitRange", "kojo-sandbox")
	assert.Equal(t, "kojo-sandboxes", get(lr, "metadata", "namespace"))
	limits, _ := get(lr, "spec", "limits").([]any)
	require.Len(t, limits, 1)
	assert.Equal(t, "Container", get(limits[0], "type"))
	assert.Equal(t, map[string]any{"cpu": "250m", "memory": "512Mi"}, get(limits[0], "defaultRequest"))
	assert.Equal(t, map[string]any{"cpu": "2", "memory": "4Gi"}, get(limits[0], "default"))
	assert.Nil(t, get(limits[0], "max"), "a maximum would refuse a kit's pod; sandbox.max_resources lowers it instead")

	assert.False(t, has(mustRender(t, "sandbox.limitRange.enabled=false"), "LimitRange", "kojo-sandbox"))
}

const vapAPI = "--api-versions=admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy"

// TestSandboxAdmissionPolicy: what kōjō may create in the sandbox namespace
// is narrowed again at admission, so a kōjō that is compromised cannot use
// its Role to start a pod on the node's network, kernel or files. The CEL is
// exercised on a cluster by test/conformance (TestK8s).
func TestSandboxAdmissionPolicy(t *testing.T) {
	assert.False(t, has(mustRender(t), "ValidatingAdmissionPolicy", "kojo-kojo-sandboxes"),
		"only rendered when the cluster serves ValidatingAdmissionPolicy")
	assert.False(t, has(mustRender(t, vapAPI, "sandbox.admissionPolicy.enabled=false"), "ValidatingAdmissionPolicy", "kojo-kojo-sandboxes"))

	expressions := func(vap object) string {
		var all []string
		for _, key := range []string{"variables", "validations", "matchConditions"} {
			list, _ := get(vap, "spec", key).([]any)
			for _, v := range list {
				all = append(all, fmt.Sprint(get(v, "expression")))
			}
		}
		return strings.Join(all, "\n")
	}

	objs := mustRender(t, vapAPI, "sandbox.runtimeClassName=gvisor")
	vap := find(t, objs, "ValidatingAdmissionPolicy", "kojo-kojo-sandboxes")
	assert.Equal(t, "Fail", get(vap, "spec", "failurePolicy"), "an expression that cannot be evaluated refuses")
	var resources []any
	for _, r := range get(vap, "spec", "matchConstraints", "resourceRules").([]any) {
		resources = append(resources, get(r, "resources").([]any)...)
	}
	assert.Subset(t, resources, []any{"pods", "sandboxtemplates", "sandboxes"})
	cel := expressions(vap)
	for _, field := range []string{"privileged", "hostNetwork", "hostPID", "hostIPC", "hostPath",
		"runtimeClassName", "serviceAccountName", "automountServiceAccountToken"} {
		assert.Contains(t, cel, field)
	}
	assert.Contains(t, cel, "['gvisor']", "the configured RuntimeClass only")

	binding := find(t, objs, "ValidatingAdmissionPolicyBinding", "kojo-kojo-sandboxes")
	assert.Equal(t, "kojo-kojo-sandboxes", get(binding, "spec", "policyName"))
	assert.Equal(t, []any{"Deny"}, get(binding, "spec", "validationActions"))
	assert.Equal(t, map[string]any{"kubernetes.io/metadata.name": "kojo-sandboxes"},
		get(binding, "spec", "matchResources", "namespaceSelector", "matchLabels"), "the sandbox namespace only")

	// On Kata a kit that needs Docker runs privileged, inside its VM: the
	// policy then allows privileged, and only with the Kata RuntimeClass.
	cel = expressions(find(t, mustRender(t, vapAPI), "ValidatingAdmissionPolicy", "kojo-kojo-sandboxes"))
	assert.NotContains(t, cel, "privileged")
	assert.Contains(t, cel, "['kata']")
}

// TestSandboxEgressAlsoInTheReleaseNamespace: sandboxes ran in the release
// namespace before they had one of their own. A sandbox pod an upgrade left
// there stays locked down until it is deleted.
func TestSandboxEgressAlsoInTheReleaseNamespace(t *testing.T) {
	objs := mustRender(t, "networkPolicy.cilium.enabled=true")
	assert.Equal(t, []any{"kojo-sandboxes", "kojo"}, namespacesOf(objs, "NetworkPolicy", "kojo-sandbox-egress"))
	assert.Equal(t, []any{"kojo-sandboxes", "kojo"}, namespacesOf(objs, "CiliumNetworkPolicy", "kojo-sandbox-egress"))
}

func TestSandboxNamespaceWarnings(t *testing.T) {
	assert.Contains(t, installNotes(t), "does not serve ValidatingAdmissionPolicy",
		"helm cannot see the cluster's API here, so it says the policy is missing")
	assert.NotContains(t, installNotes(t, "sandbox.admissionPolicy.enabled=false"), "ValidatingAdmissionPolicy")
}

// TestKojoReadsTheControllerVersion: `kojo doctor` names the Agent Sandbox
// version from the image tag of the controller's Deployment, which is in
// agent-sandbox-system, outside the sandbox namespace. Without a grant there
// doctor says "unknown version". The grant is one get on that one object.
// The chart makes it when it installs Agent Sandbox itself (the namespace is
// in the release then) and otherwise only when asked: the namespace may not
// exist yet, or may not be the installer's to write to.
func TestKojoReadsTheControllerVersion(t *testing.T) {
	const name = "kojo-kojo-controller-version"
	assert.False(t, has(mustRender(t), "Role", name), "not by default when Agent Sandbox is installed separately")

	for _, set := range []string{"agentSandbox.install=true", "rbac.controllerVersion=true"} {
		objs := mustRender(t, set)
		role := find(t, objs, "Role", name)
		assert.Equal(t, "agent-sandbox-system", get(role, "metadata", "namespace"), set)
		assert.Equal(t, []any{map[string]any{
			"apiGroups": []any{"apps"}, "resources": []any{"deployments"},
			"resourceNames": []any{"agent-sandbox-controller"}, "verbs": []any{"get"},
		}}, get(role, "rules"), "%s: one object, read-only", set)
		binding := find(t, objs, "RoleBinding", name)
		assert.Equal(t, "agent-sandbox-system", get(binding, "metadata", "namespace"), set)
		assert.Equal(t, name, get(binding, "roleRef", "name"), set)
		assert.Equal(t, []any{map[string]any{"kind": "ServiceAccount", "name": "kojo", "namespace": "kojo"}}, get(binding, "subjects"), set)
	}

	assert.False(t, has(mustRender(t, "agentSandbox.install=true", "rbac.create=false"), "Role", name), "rbac.create=false creates no Role at all")
	assert.False(t, has(mustRender(t, "rbac.controllerVersion=true", "sandbox.driver=e2b", "proxy.advertiseURL=http://proxy.example:3128"), "Role", name), "only the k8s driver reads it")
}
