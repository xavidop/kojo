package chart_test

import (
	"fmt"
	"strings"
	"testing"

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
		{"own namespace", []string{"sandbox.namespace=kojo-sandboxes"}},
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
			for _, secret := range []string{"DATABASE_URL", "KOJO_POSTGRES_PASSWORD", "KOJO_SESSION_SECRET", "KOJO_BOOTSTRAP_TOKEN", "SERVER_ONLY"} {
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

	cr := find(t, objs, "ClusterRole", "kojo-kojo-runtimeclasses")
	assert.Equal(t, []any{map[string]any{
		"apiGroups": []any{"node.k8s.io"}, "resources": []any{"runtimeclasses"}, "verbs": []any{"get", "list", "watch"},
	}}, get(cr, "rules"), "cluster-wide, kōjō only reads RuntimeClasses")
}
