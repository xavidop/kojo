# kōjō Helm chart

[kōjō 工場](https://xavidop.github.io/kojo/) is a self-hosted software factory: agents that build features, fix bugs, review pull requests and audit security. This chart runs it on Kubernetes. Every session works in a Kubernetes Agent Sandbox, and the sandboxes reach the network only through kōjō's egress proxy.

The chart installs:

- **kōjō** (`kojo serve`): a Deployment that serves the dashboard, the API, the forge and Slack webhooks and MCP, and runs the sessions and the scheduler.
- **kojo-proxy** (`kojo proxy`): the egress proxy of the sandboxes, two replicas by default, with its CA and admin token.
- **RBAC** for the k8s sandbox driver, and the **NetworkPolicy** that locks sandbox pods down to the proxy.
- Optionally a bundled **Postgres with pgvector**, and optionally **Kubernetes Agent Sandbox** itself.

## Install

Install the chart from the OCI registry or from the chart repository. Both carry the same chart.

```bash
helm install kojo oci://ghcr.io/xavidop/charts/kojo --version <version> -n kojo --create-namespace
```

```bash
helm repo add kojo https://xavidop.github.io/kojo
helm repo update
helm install kojo kojo/kojo -n kojo --create-namespace
```

Chart versions follow kōjō's releases. The chart for `vX.Y.Z` has version and appVersion `X.Y.Z`, so by default it runs `ghcr.io/xavidop/kojo:X.Y.Z`. Kubernetes 1.25 or later is required.

Before the first session can run, the cluster needs three things the chart does not install by default:

1. **Kubernetes Agent Sandbox v1.0.12.** Set `agentSandbox.install=true`, or install that release yourself. See [Agent Sandbox](#agent-sandbox).
2. **A RuntimeClass that isolates.** `sandbox.runtimeClassName` is `kata` by default. See [Sandboxes](#sandboxes).
3. **A CNI that enforces NetworkPolicy.** Without one, the sandbox egress policy exists but does nothing.

A first install for a look around, with the model keys in a Secret you created:

```bash
kubectl create namespace kojo
kubectl -n kojo create secret generic kojo-env --from-literal=ANTHROPIC_API_KEY=...
helm install kojo oci://ghcr.io/xavidop/charts/kojo --version <version> -n kojo \
  --set agentSandbox.install=true \
  --set secrets.existingSecret=kojo-env
kubectl -n kojo exec deploy/kojo -- kojo doctor -f /etc/kojo/kojo.yaml
```

`kojo doctor` checks the database, the migrations, the sandbox driver and its isolation level, that the proxy really blocks egress, each proxy replica, the forges and the models. Run it after every change to the install.

## kojo.yaml

kōjō reads one deployment file, `kojo.yaml`. It holds what the process needs to start: the public URL, sign-in, the database, the forges, Slack, the model providers and the sandbox driver. Skills, schedules, budgets and policies are not in it: those are changed live in the dashboard and stored in Postgres.

The chart builds the file from three layers, the later ones winning:

1. **The chart's defaults**: `server.public_url` (the first Ingress host, else the first HTTPRoute hostname, else the Service's in-cluster address), the generated session secret, the bootstrap API token, `secrets.key: ${KOJO_SECRETS_KEY:-}`, and the `fast` and `strong` model tiers on Anthropic.
2. **`config`**, your part of `kojo.yaml`, as a map.
3. **The keys the chart owns**, which must agree with the objects it creates. They come from the chart's own values, and the chart fails when `config` sets one:

   | Key of `kojo.yaml` | Set it with |
   |---|---|
   | `server.listen` | always `:8080` (`service.port` is the Service's port) |
   | `database.url` | `database.*` or `postgresql.*` |
   | `sandbox.driver` | `sandbox.driver` |
   | `sandbox.k8s.namespace` | `sandbox.namespace` |
   | `sandbox.k8s.runtime_class` | `sandbox.runtimeClassName` |
   | `sandbox.k8s.proxy_image` | `image.*` |
   | `sandbox.proxy.*` | `proxy.*` (`private_hosts` is `proxy.privateHosts`, `allow_private` is `proxy.allowPrivate`, `max_conns_per_sandbox` is `proxy.maxConnsPerSandbox`, `idle_timeout` is `proxy.idleTimeout`, `upstream_ca_file` is `proxy.upstreamCA`) |

The result goes into the ConfigMap `<fullname>-config`, mounted at `/etc/kojo/kojo.yaml` in the kōjō pods. A change to it rolls them.

The kojo-proxy pods get a file of their own, `<fullname>-proxy-config`, with the `sandbox.proxy` section and nothing else, made from the `proxy.*` values (also when `existingConfigMap` is set). `kojo proxy` reads that section alone, so the proxy needs none of kōjō's credentials.

```yaml
config:
  server:
    public_url: https://kojo.example.com
    auth:
      oidc:
        issuer: https://accounts.google.com
        client_id: ${OIDC_CLIENT_ID}
        client_secret: ${OIDC_CLIENT_SECRET}
      admins: [you@example.com]
  forges:
    github:
      app_id: ${GITHUB_APP_ID}
      private_key_file: /secrets/github-app.pem
      webhook_secret: ${GITHUB_WEBHOOK_SECRET}
  chat:
    slack:
      mode: socket
      bot_token: ${SLACK_BOT_TOKEN}
      app_token: ${SLACK_APP_TOKEN}
  models:
    budgets:
      per_session_usd: 10
      per_day_usd: 200
```

`${NAME}` and `${NAME:-default}` are kōjō's references to environment variables. The chart never runs `config` through Helm's `tpl`, so they reach kōjō untouched. kōjō refuses to start when the file names a variable that is not set, and it rejects keys it does not know.

kōjō replaces a reference in the parsed document, so a value is one YAML scalar whatever it holds: a token with a `#`, or a PEM key with line breaks. The chart still puts a value that is exactly one reference in double quotes, which keeps a numeric-looking token a string. Mounting the GitHub App's private key as a file (`private_key_file`, with `extraVolumes` and `extraVolumeMounts`) remains the tidier way to pass it.

`existingConfigMap` names a ConfigMap you manage, with the whole file under the key `kojo.yaml`. The chart then ignores `config`, adds nothing and checks nothing: the file must set the owned keys itself, from the [variables the chart injects](#environment-variables-set-by-the-chart).

## Secrets

Secret values do not go in `config`. `config` names a variable, and the chart puts the value in the environment.

- **`secrets.existingSecret`** names a Secret you manage. Each of its keys becomes an environment variable. Use this in production.
- **`secrets.create`** is a map of `NAME: value` pairs that the chart stores in `<fullname>-secrets`. It is handy in development, but the values end up in Helm's release history.

The model providers read their usual variables from the same place: `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `OPENROUTER_API_KEY`.

The kojo-proxy pods get none of it: their environment is `KOJO_PROXY_ADMIN_TOKEN` and `proxy.extraEnv`. A credential the proxy injects into sandbox requests travels from kōjō over the admin API, per sandbox, and is never in the proxy's environment.

### What the chart generates

The chart makes five values itself, once. On every later upgrade it reads them back from the cluster (`lookup`) and keeps them.

| Secret | Key | What it is | Turn it off with |
|---|---|---|---|
| `<fullname>-generated` | `KOJO_SESSION_SECRET` | signs the dashboard's session cookie | `auth.sessionSecret.generate=false` |
| `<fullname>-generated` | `KOJO_BOOTSTRAP_TOKEN` | an admin API token, used while `config` has no sign-in method | `auth.bootstrapToken.enabled=false` |
| `<fullname>-generated` | `KOJO_PROXY_ADMIN_TOKEN` | bearer token of the proxy's admin API | `proxy.adminToken.existingSecret` |
| `<fullname>-generated` | `KOJO_SECRETS_KEY` | `secrets.key`, which seals the logins of MCP servers (64 letters and digits) | `secretsKey.generate=false` |
| `<fullname>-proxy-ca` | `tls.crt`, `tls.key` | the proxy's CA (ECDSA P-256, ten years) | `proxy.ca.existingSecret` |
| `<fullname>-postgresql` | `password` | password of the bundled Postgres | `postgresql.auth.existingSecret` |

`lookup` needs a cluster. `helm template` and tools that render without one (Argo CD, for example) see no Secret, and would make new values on every render: a new CA that no running sandbox trusts, a new session key that signs everyone out, a new secrets key that opens none of the stored logins. With those tools, turn every generator off and bring your own Secrets (for the secrets key: `secretsKey.generate=false` and `KOJO_SECRETS_KEY` in `secrets.existingSecret`). `ci/render/bring-your-own-values.yaml` in the repository is a complete example.

While `secretsKey.generate` is on, the pods get the generated key: it is an `env` entry, which wins over the `envFrom` that loads `secrets.existingSecret`, so a `KOJO_SECRETS_KEY` there is not used. A `KOJO_SECRETS_KEY` in `secrets.create` fails the render. To bring your own key on a release that has a generated one, copy the generated key into your Secret first, then turn the generator off: from that upgrade on the pods no longer read the key from `<fullname>-generated`, and while another generated value is still on, the upgrade also deletes the key from it. The Secret still holds the other generated values, which the pods go on reading (the session secret, the bootstrap token, the proxy's admin token), so do not delete it while any generator is on.

To rotate a generated value, delete its key from the Secret and run `helm upgrade`. Sandboxes started before a CA rotation stop trusting the proxy; let them finish first. The secrets key is the exception: a deleted key leaves every stored login to be connected again. Rotate it through `secrets.previous_keys` instead, as the [Helm page of the docs](https://xavidop.github.io/kojo/docs/deploy/helm/#the-secrets-key) says.

`<fullname>-generated` carries `helm.sh/resource-policy: keep`, as the bundled Postgres's password Secret does, so `helm uninstall` leaves it in the namespace with every value in it: the session secret, the bootstrap token and the proxy's admin token as well as the secrets key. The secrets key guards logins stored in a database that outlives the release, and a reinstall that made a new one could open none of them. A reinstall under the same release name and namespace takes the Secret over and keeps its values. To remove them for good, delete the Secret after the uninstall (see [Database](#database)).

### Sign-in

kōjō refuses to start without a sign-in method. So while `config` sets neither `server.auth.oidc` nor `server.auth.tokens`, the chart adds an admin API token named `bootstrap`:

```bash
kubectl -n kojo get secret kojo-generated -o jsonpath='{.data.KOJO_BOOTSTRAP_TOKEN}' | base64 -d
```

Configure OIDC (or your own tokens) and the chart drops it from the file.

## Database

Postgres is kōjō's only dependency: the job queue, the sessions, team memory (pgvector), the audit log, the schedules and the runtime config all live in it. `kojo serve` runs the migrations when it starts.

- **`postgresql.enabled: true`** (the default) runs one Postgres replica with pgvector, as the StatefulSet `<fullname>-postgresql` with an 8Gi volume. It has no replication and no backups. Its password Secret survives `helm uninstall`, like its volume, so a reinstall under the same name opens the same database. So does `<fullname>-generated`, whose secrets key opens the logins stored in that database. To remove an install whole, delete both Secrets after `helm uninstall`: `kubectl -n <namespace> delete secret <fullname>-generated <fullname>-postgresql`, then the volume claim `data-<fullname>-postgresql-0`.
- **`database.externalUrl`** points at a Postgres you run, and **`database.existingSecret`** names a Secret that holds the URL (key `database.existingSecretKey`, default `DATABASE_URL`). Both need `postgresql.enabled=false`. The database must have the `vector` extension available, and the user must be allowed to create it or find it created.

```bash
kubectl -n kojo create secret generic kojo-database \
  --from-literal=DATABASE_URL='postgres://kojo:...@db.internal:5432/kojo?sslmode=require'
helm upgrade kojo oci://ghcr.io/xavidop/charts/kojo -n kojo --reuse-values \
  --set postgresql.enabled=false --set database.existingSecret=kojo-database
```

## Sandboxes

`sandbox.driver: k8s` runs each session in a [Kubernetes Agent Sandbox](https://github.com/kubernetes-sigs/agent-sandbox). kōjō creates the Agent Sandbox objects at runtime: a SandboxTemplate per skill and kit, a SandboxWarmPool per template, and a SandboxClaim per session. The chart ships the permissions for that, and nothing else of them.

- **`sandbox.namespace`** is where sandboxes run. Empty: the chart creates `<release namespace>-sandboxes`, and `helm uninstall` deletes it with every sandbox in it. A namespace you name must exist; the chart puts the Role, the RoleBinding, the LimitRange and the egress policies there and leaves its labels to you. It cannot be the release namespace, because kōjō may run commands in every pod of the sandbox namespace. See [The sandbox namespace](#the-sandbox-namespace).
- **`sandbox.runtimeClassName`** is the RuntimeClass of the sandbox pods. The chart does not install a runtime: the RuntimeClass must exist.
  - `kata` (the default) gives each sandbox its own kernel in a small VM. It is what a session needs to run its own Docker daemon. The nodes need hardware virtualization: bare metal, or VMs with nested virtualization. A session with its own Docker daemon runs in a privileged container, so the nodes' containerd or CRI-O must set `privileged_without_host_devices = true` for the Kata handler (kata-deploy sets it); otherwise Kata passes every device of the node into the VM.
  - `gvisor` runs sandboxes on a user-space kernel, for nodes that cannot run VMs. A session cannot run Docker inside it.
  - `kojo doctor` refuses a RuntimeClass that does not isolate (plain `runc`) outside development mode.
- **The sandbox image** is the skill's: its kit names it. A kit that names none runs `config.sandbox.image`, which defaults to `ghcr.io/xavidop/kojo-toolchain` at the version of kōjō: a Debian with git, a C toolchain, Python, Node.js and Go, running as the user `agent` (uid 1000) in `/workspace`. An image of your own needs sh, git, tar and the usual coreutils, and that same user.

### Agent Sandbox

The chart is tested with Agent Sandbox **v1.0.12** and vendors that release's manifest (`files/agent-sandbox/sandbox-with-extensions.yaml`, byte for byte; `VERSION` records its sha256).

- **`agentSandbox.install: false`** (the default): the cluster has Agent Sandbox already, or you install it:

  ```bash
  kubectl apply --server-side -f https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v1.0.12/sandbox-with-extensions.yaml
  ```

- **`agentSandbox.install: true`**: the release renders the vendored manifest as it is. That is the namespace `agent-sandbox-system`, the controller with its ServiceAccount, RBAC and Service, and four CRDs (`Sandbox` in `agents.x-k8s.io/v1beta1`; `SandboxTemplate`, `SandboxClaim` and `SandboxWarmPool` in `extensions.agents.x-k8s.io/v1beta1`). Nothing in it is configurable from the chart. Use it on a cluster that has no Agent Sandbox and where one kōjō release owns it: a second release that also installs it conflicts with the first, and so does a copy installed by hand.

With `agentSandbox.keepCRDs: true` (the default) the CRDs carry `helm.sh/resource-policy: keep`, so `helm uninstall` leaves them. Deleting a CRD deletes every object of its kind in every namespace. After an uninstall, remove them by hand when nothing uses them.

`agentSandbox.version` states the release; it is not a switch. Another value fails the render.

### RBAC

`rbac.create` binds the kōjō ServiceAccount to a Role in the sandbox namespace, and nowhere else. It grants what the k8s driver calls and nothing more:

| API group | Resources | Verbs |
|---|---|---|
| `agents.x-k8s.io` | `sandboxes` | get |
| `extensions.agents.x-k8s.io` | `sandboxtemplates`, `sandboxwarmpools` | get, list, create, update, patch, delete |
| `extensions.agents.x-k8s.io` | `sandboxclaims` | get, list, create, patch, delete |
| core | `pods` | get, list |
| core | `pods/exec` | get, create |
| core | `configmaps` | get, create, update |
| `networking.k8s.io` | `networkpolicies` | list |
| `cilium.io` | `ciliumnetworkpolicies` | list |

The Agent Sandbox controller makes the Sandbox, its pod and its workspace volume, so kōjō creates none of them. `rbac.clusterRole` adds a ClusterRole to read RuntimeClasses (`node.k8s.io`), which are cluster-scoped. `kojo doctor` uses it to check `sandbox.runtimeClassName`. Turn it off if you may not create cluster-scoped objects; the check is then skipped.

One grant is outside the sandbox namespace: get on the Deployment `agent-sandbox-controller` in `agent-sandbox-system`, so `kojo doctor` names the Agent Sandbox version it found instead of "unknown version". The chart adds it with `agentSandbox.install`. With Agent Sandbox installed separately, set `rbac.controllerVersion: true`: the namespace has to exist before the release, and you need the right to create a Role in it.

### The sandbox namespace

- **Pod Security.** The namespace the chart creates is labelled `pod-security.kubernetes.io/enforce` with `sandbox.podSecurity`: `baseline` by default, `privileged` when `sandbox.runtimeClassName` starts with `kata`. On Kata a kit that needs Docker runs a privileged container inside the pod's own VM, which `baseline` refuses; the admission policy keeps the rest of `baseline` there. `restricted` is not offered: it needs `runAsNonRoot`, and the workspace's init container runs as root, as most kit images do.
- **`sandbox.limitRange`** gives a container that names no requests or limits 250m CPU and 512Mi requested, and 2 CPUs and 4Gi as its limit: the workspace's init container, and a kit without `resources`. The built-in kits name CPU and memory, which `config.sandbox.max_resources` caps. There is no maximum, which would refuse a kit's pod.
- **`sandbox.admissionPolicy`** adds a ValidatingAdmissionPolicy and its binding for the sandbox namespace (Kubernetes 1.30 and later). It refuses pods, SandboxTemplates and Sandboxes that use the node's network, process or IPC namespace, mount a hostPath, run a privileged container (allowed when the level is `privileged`), use a RuntimeClass other than `sandbox.runtimeClassName` or a ServiceAccount other than `default`, or mount a ServiceAccount token. Pod Security looks at pods only; the policy also covers the templates kōjō writes. It is rendered when the cluster serves the API. With `helm template`, pass `--api-versions admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy`.

**Upgrading from a chart that ran sandboxes in the release namespace.** An empty `sandbox.namespace` used to mean the release namespace. The upgrade moves sandboxes to `<release namespace>-sandboxes` and removes kōjō's Role from the release namespace. Upgrade when no session is running (a running session loses its sandbox and fails), and unset `sandbox.namespace` if it named the release namespace. The claims, warm pools, templates and `kojo-proxy-ca` ConfigMap kōjō made in the release namespace stay there, unmanaged; the sandbox egress policy stays there too, and NOTES lists them. Delete them:

```bash
kubectl -n kojo delete sandboxclaims,sandboxwarmpools,sandboxtemplates,configmaps -l app.kubernetes.io/managed-by=kojo
```

**Upgrading from chart 0.6.0 or earlier with `helm template` or Argo CD.** Charts after 0.6.0 generate the secrets key by default (`secretsKey.generate: true`). Without a cluster to `lookup`, every render makes a new key, and no login stored under the last one can be opened any more. Before that upgrade, set `secretsKey.generate: false` and put `KOJO_SECRETS_KEY` in your own Secret (`secrets.existingSecret`, at least 32 bytes, for example `openssl rand -hex 32`). `helm upgrade` against a cluster needs nothing: it generates the key once and keeps it.

### Sandboxes at an E2B-compatible service

`sandbox.driver: e2b` runs the sandboxes outside the cluster, at E2B Cloud, a self-hosted E2B or CubeSandbox, while kōjō and kojo-proxy stay in it. The chart then creates no Role for sandboxes and no sandbox egress policy: the service's own firewall restricts each sandbox to one destination, kojo-proxy.

- Put the service's settings in `config.sandbox.e2b` (`api_key` from a variable of your Secret, `template`). See the [sandboxes page](https://xavidop.github.io/kojo/docs/sandboxes/e2b/).
- The service's sandboxes must be able to connect to kojo-proxy. `proxy.external.enabled: true` adds the Service `<fullname>-proxy-external` with the proxy port only (the admin API is not on it); `proxy.external.annotations` and `loadBalancerSourceRanges` take your cloud's load balancer settings and the addresses the sandboxes come from.
- Set `proxy.advertiseURL` to that Service's external address, as `http://<address>:3128`. An IPv4 address is best: kōjō resolves a name itself and hands sandboxes the address, since a sandbox cannot look names up.

```yaml
sandbox:
  driver: e2b
proxy:
  advertiseURL: http://203.0.113.7:3128
  external:
    enabled: true
secrets:
  existingSecret: kojo-env     # holds E2B_API_KEY
config:
  sandbox:
    ttl: 1h
    e2b:
      api_key: ${E2B_API_KEY}
      template: kojo-toolchain
```

## The egress proxy and the sandbox lock-down

A sandbox runs untrusted code: the repository's, and what the model writes. Two things keep it from the network and from your credentials.

**kojo-proxy** (`proxy.enabled`, required by the k8s driver) is the only way out. For each sandbox, kōjō pushes the session's allowlist and credentials to the proxy's admin API. The proxy denies every host that is not on the allowlist. On requests to allowed hosts it sets the real credential, so the sandbox itself only ever holds a placeholder. For those hosts it terminates TLS with its own CA, which the sandbox trusts.

- The Service `<fullname>-proxy` has the proxy port, `3128`, which sandboxes use. The headless Service `<fullname>-proxy-admin` has the admin API, `3129` (bearer token; `/healthz` and `/readyz` are open for the probes), with one address per replica, ready or not.
- `proxy.replicaCount` replicas (default 2) each hold every sandbox's policy in memory. kōjō resolves `<fullname>-proxy-admin` every 5 seconds (`sandbox.proxy.admin_discovery: dns`), sends every policy and every delete to each replica, and sends a replica that restarted, appeared or missed something what it lacks.
- A replica's readiness probe is `/readyz`: a new or restarted replica takes no sandbox traffic until a kōjō server has sent it the policies, or until `proxy.syncTimeout` (default `30s`) has passed with no kōjō server to do it, after which it holds nothing and refuses every sandbox.
- `proxy.pdb` keeps one replica available through node drains; `proxy.podAntiAffinity: soft` prefers a node per replica (`hard` requires it), and `proxy.topologySpreadConstraints` can spread them over zones.
- Every replica mounts the CA from one Secret, so a sandbox trusts whichever replica it reaches. Only the proxy pods mount the CA's private key. A render without access to the cluster (`helm template`, Argo CD) cannot find the generated CA Secret and makes a new CA each time; with several replicas, use `proxy.ca.existingSecret` there.
- The proxy refuses private, loopback and link-local destinations, allowlisted or not, so a sandbox cannot use it to reach the cluster's or the cloud's internal services. Name a forge on a private network (a Forgejo or GitLab in the cluster, a GitHub Enterprise Server on your LAN) in `proxy.privateHosts`: those hosts may resolve to private addresses, every other host still may not. Add `proxy.upstreamCA.existingSecret` when its certificate comes from a private CA. `proxy.allowPrivate: true` opens private addresses to every allowlisted host. Link-local and cloud metadata addresses stay refused either way.

**The sandbox egress policy** (`networkPolicy.sandboxEgress.enabled`, on by default) selects the pods labelled `kojo.dev/sandbox: "true"` and allows them:

- no ingress at all (kōjō reaches a sandbox through the Kubernetes API, not over the pod network);
- egress to the kojo-proxy pods on port 3128;
- no DNS: the k8s driver gives sandboxes the proxy's address, not its name.

Everything else is dropped: DNS, the internet, the Kubernetes API, other pods, other sandboxes and the proxy's admin port.

DNS stays closed because it is a way out of a sandbox: the cluster's resolver forwards any name it is asked for, so code in a sandbox that looks up `<data>.<a domain its author owns>` sends the data to that domain's name servers, and reads answers back. `networkPolicy.sandboxEgress.dns.enabled` opens it, to the peers in `networkPolicy.sandboxEgress.dns.peers` (by default the `kube-dns` pods in `kube-system`). Turn it on only when kōjō cannot resolve the proxy's name itself, which is when it runs outside the cluster: the sandboxes then get the name.

`networkPolicy.cilium.enabled` adds the same rules as a `CiliumNetworkPolicy`, for clusters where Cilium is the CNI. With DNS on, DNS then goes through Cilium's DNS proxy and is allowed by the `CiliumNetworkPolicy` only, and `networkPolicy.cilium.dnsPatterns` (default `["*"]`) narrows the names a sandbox may resolve. In a pattern `*` stands for one label, and Cilium refuses a name no pattern matches, which ends the resolver's walk through its search list: `["*.svc.cluster.local"]` does not match `kojo-proxy.kojo.svc.cluster.local`, and the patterns have to match the search-list names the resolver tries before the proxy's.

Both policies carry the label `app.kubernetes.io/component: sandbox-egress`. The k8s driver looks for it and reports egress as enforced only when it finds one in the sandbox namespace. A policy needs a CNI that enforces it; `kojo doctor` starts a test sandbox and tries a blocked connection to make sure.

`networkPolicy.enabled` is separate. It adds NetworkPolicies for the pods the chart runs: kōjō's HTTP port from `networkPolicy.ingressFrom`, its metrics port from `networkPolicy.metricsFrom` only (empty: from no pod, since metrics take no credentials), the proxy's port 3128 from sandboxes only and its admin port from kōjō only, and Postgres from kōjō only. It is off by default, because an ingress controller's namespace has to be named in `networkPolicy.ingressFrom` first; until it is on, `kojo doctor` warns that any pod can reach Postgres, the proxy's admin port and the metrics port (the chart sets `server.network_policy` in kojo.yaml).

## Environment variables set by the chart

The chart sets these variables in the kōjō container. The rendered `kojo.yaml` reads the first five; an `existingConfigMap` can read all of them. The kojo-proxy container gets `KOJO_PROXY_ADMIN_TOKEN` and `proxy.extraEnv`, nothing else.

| Variable | When | Value |
|---|---|---|
| `DATABASE_URL` | always | the bundled Postgres, `database.externalUrl`, or the key of `database.existingSecret` |
| `KOJO_SESSION_SECRET` | `auth.sessionSecret.generate` | from `<fullname>-generated` |
| `KOJO_BOOTSTRAP_TOKEN` | `auth.bootstrapToken.enabled` | from `<fullname>-generated` |
| `KOJO_SECRETS_KEY` | `secretsKey.generate` | from `<fullname>-generated` |
| `KOJO_PROXY_ADMIN_TOKEN` | `proxy.enabled` | from `<fullname>-generated`, or `proxy.adminToken.existingSecret` |
| `KOJO_PROXY_ADVERTISE_URL` | `proxy.enabled` | `http://<fullname>-proxy.<namespace>.svc:3128`, or `proxy.advertiseURL` |
| `KOJO_PROXY_ADMIN_URL` | `proxy.enabled` | `http://<fullname>-proxy-admin.<namespace>.svc:3129`, the headless Service of the replicas' admin ports |
| `KOJO_SANDBOX_NAMESPACE` | always | `sandbox.namespace`, or `<release namespace>-sandboxes` |
| `KOJO_POSTGRES_PASSWORD` | `postgresql.enabled` | the bundled Postgres password, which `DATABASE_URL` expands |
| the keys of `secrets.existingSecret` and `secrets.create` | when set | `envFrom` |

The pods run with `enableServiceLinks: false`, so Kubernetes adds no `<SERVICE>_PORT` variables of its own.

An `existingConfigMap` must contain at least this, next to your own settings:

```yaml
database:
  url: "${DATABASE_URL}"
sandbox:
  driver: k8s
  k8s:
    namespace: "${KOJO_SANDBOX_NAMESPACE}"
    runtime_class: kata
  proxy:
    mode: remote
    listen: ":3128"
    admin_listen: ":3129"
    advertise_url: "${KOJO_PROXY_ADVERTISE_URL}"
    admin_url: "${KOJO_PROXY_ADMIN_URL}"
    # KOJO_PROXY_ADMIN_URL names every proxy replica: without this line kōjō
    # would drive one of them only.
    admin_discovery: dns
    admin_token: "${KOJO_PROXY_ADMIN_TOKEN}"
    sync_timeout: 30s
    ca_cert_file: /var/run/kojo/proxy-ca/tls.crt
    ca_key_file: /var/run/kojo/proxy-ca/tls.key
```

## Replicas

Every kōjō replica serves HTTP and runs sessions (`config.server.workers` at a time, 4 by default). The scheduler runs in one replica at a time: the replicas elect it with a Postgres advisory lock, so there is no Kubernetes Lease and no extra permission. Sessions are checkpointed to Postgres, and another replica resumes the sessions of a pod that went away.

- `replicaCount` is 2 by default, with a PodDisruptionBudget (`pdb`) that keeps one available.
- `podAntiAffinity: soft` prefers a node per replica. `hard` requires it. `affinity`, when set, replaces the preset.
- More than one replica needs a shared session secret. The chart generates one; if you turn that off, set `config.server.auth.session_secret`, or the chart fails.
- kojo-proxy has replicas of its own (`proxy.replicaCount`, 2 by default), with their own PodDisruptionBudget and anti-affinity; see [The egress proxy and the sandbox lock-down](#the-egress-proxy-and-the-sandbox-lock-down).

## Traffic

- The Service `<fullname>` exposes kōjō's HTTP port: the dashboard, the API, the webhooks of the forges and of Slack's http mode, MCP, `/healthz` and `/readyz`.
- The ClusterIP Service `<fullname>-metrics` exposes the metrics port, 9090, with `/metrics` only. It is separate so that exposing the HTTP Service, through a LoadBalancer or an Ingress, never publishes the metrics.
- **`ingress`** and **`gatewayAPI`** route to it. Forges need to reach `/` from outside to deliver webhooks. Slack in socket mode needs no inbound route at all. Microsoft Teams calls `/teams/messages` from the internet over HTTPS; the default route, which sends every path to kōjō, covers it, and a route limited to chosen paths must list it. The dashboard polls and needs no special timeout; the MCP endpoint (`/mcp`) may answer with a stream, so raise the read timeout of your ingress controller (or set `gatewayAPI.timeouts`) if MCP clients come through it.
- **`serviceMonitor`** creates a Prometheus Operator ServiceMonitor that scrapes `/metrics` on the metrics port.
- The liveness and startup probes use `/healthz`, the readiness probe `/readyz`.

## Values

Every value the chart accepts, with its default and what it does.

| Key | Default | Description |
|---|---|---|
| `image.repository` | `ghcr.io/xavidop/kojo` | Image of the kōjō and kojo-proxy pods. |
| `image.tag` | `""` | Image tag. Empty means the chart's appVersion. |
| `image.digest` | `""` | `sha256:...` digest. When set, it is used instead of the tag. |
| `image.pullPolicy` | `IfNotPresent` | Image pull policy. |
| `replicaCount` | `2` | kōjō replicas. |
| `config` | `{}` | Your part of `kojo.yaml`, as a map. |
| `existingConfigMap` | `""` | A ConfigMap with the whole file under `kojo.yaml`. It replaces `config`. |
| `secrets.existingSecret` | `""` | A Secret loaded with `envFrom`. |
| `secrets.create` | `{}` | `NAME: value` pairs stored in `<fullname>-secrets` and loaded with `envFrom`. |
| `auth.sessionSecret.generate` | `true` | Generate and keep the session cookie key. |
| `auth.bootstrapToken.enabled` | `true` | Add an admin API token while `config` has no sign-in method. |
| `secretsKey.generate` | `true` | Generate and keep the key the logins of MCP servers are sealed with (`KOJO_SECRETS_KEY`). |
| `database.externalUrl` | `""` | URL of an external Postgres. |
| `database.existingSecret` / `existingSecretKey` | `""` / `DATABASE_URL` | A Secret that holds the URL, and its key. |
| `postgresql.enabled` | `true` | Run the bundled Postgres with pgvector. |
| `postgresql.image.repository` / `tag` / `digest` / `pullPolicy` | `pgvector/pgvector` / `0.8.7-pg17` / pinned / `IfNotPresent` | Bundled Postgres image. |
| `postgresql.auth.database` / `username` | `kojo` / `kojo` | Database and user. |
| `postgresql.auth.password` | `""` | Password. Empty generates one. Letters, digits and `-._~` only. |
| `postgresql.auth.existingSecret` | `""` | A Secret with the password under `password`. |
| `postgresql.persistence.enabled` | `true` | Keep the data on a PVC. |
| `postgresql.persistence.size` | `8Gi` | PVC size. |
| `postgresql.persistence.storageClass` | `""` | StorageClass. Empty uses the default, and `-` sets `""`. |
| `postgresql.persistence.accessModes` | `[ReadWriteOnce]` | Access modes. |
| `postgresql.persistence.annotations` | `{}` | PVC annotations. |
| `postgresql.persistence.retentionPolicy` | `{}` | `persistentVolumeClaimRetentionPolicy`. |
| `postgresql.resources` | `{}` | Bundled Postgres resources. |
| `postgresql.nodeSelector` / `tolerations` / `affinity` | `{}` / `[]` / `{}` | Bundled Postgres scheduling. |
| `postgresql.podLabels` / `podAnnotations` | `{}` | Bundled Postgres pod metadata. |
| `sandbox.driver` | `k8s` | `k8s`; `e2b` for sandboxes at an E2B-compatible service; or `fake` with `config.dev: true` for tests of the chart. |
| `sandbox.namespace` | `""` | Namespace of the sandboxes. Empty: `<release namespace>-sandboxes`, created by the chart. Not the release namespace. |
| `sandbox.runtimeClassName` | `kata` | RuntimeClass of the sandbox pods (`kata`, `gvisor`, or your cluster's name). |
| `sandbox.podSecurity` | `""` | Pod Security level of the namespace the chart creates: `baseline` or `privileged`. Empty: `privileged` for a `kata*` RuntimeClass, else `baseline`. |
| `sandbox.limitRange.enabled` | `true` | A LimitRange in the sandbox namespace. |
| `sandbox.limitRange.defaultRequest` | `{cpu: 250m, memory: 512Mi}` | Requests of a sandbox container that names none. |
| `sandbox.limitRange.default` | `{cpu: "2", memory: 4Gi}` | Limits of a sandbox container that names none. |
| `sandbox.admissionPolicy.enabled` | `true` | A ValidatingAdmissionPolicy on the sandbox namespace, when the cluster serves the API. |
| `proxy.enabled` | `true` | Deploy kojo-proxy. Required by the k8s and e2b drivers. |
| `proxy.advertiseURL` | `""` | The address under which sandboxes reach kojo-proxy. Empty is the proxy's Service in the cluster. Required by the e2b driver. |
| `proxy.external.enabled` | `false` | A second Service with the proxy port only, for sandboxes outside the cluster (the e2b driver). |
| `proxy.external.type` / `port` / `nodePort` | `LoadBalancer` / `3128` / `null` | Its type and ports. |
| `proxy.external.annotations` / `loadBalancerSourceRanges` | `{}` / `[]` | Its annotations, and the source ranges its load balancer accepts. |
| `proxy.replicaCount` | `2` | kojo-proxy replicas. Each holds every sandbox's policy. |
| `proxy.syncTimeout` | `30s` | How long a new replica waits for kōjō to send it the policies before it reports ready anyway. |
| `proxy.pdb.enabled` / `minAvailable` / `maxUnavailable` | `true` / `1` / unset | PodDisruptionBudget of the proxy pods. |
| `proxy.podAntiAffinity` | `soft` | Spread the proxy pods over nodes when `proxy.affinity` is empty: `soft`, `hard` or `""`. |
| `proxy.topologySpreadConstraints` | `[]` | Topology spread constraints of the proxy pods. |
| `proxy.ca.existingSecret` | `""` | A `kubernetes.io/tls` Secret with an ECDSA CA. Empty generates one. |
| `proxy.adminToken.existingSecret` / `existingSecretKey` | `""` / `KOJO_PROXY_ADMIN_TOKEN` | A Secret with the admin token, and its key. Empty generates one. |
| `proxy.privateHosts` | `[]` | Hostnames or `*.domain` patterns that may resolve to private addresses: a forge on a private network. |
| `proxy.allowPrivate` | `false` | Let sandboxes reach every allowlisted host on private addresses; link-local and cloud metadata addresses stay refused. Prefer `proxy.privateHosts`. |
| `proxy.maxConnsPerSandbox` | `64` | The most one sandbox may have open through a proxy replica at once (tunnels, intercepted connections, plain requests in flight); one more gets HTTP 429. |
| `proxy.idleTimeout` | `5m` | How long a tunnel may carry nothing either way before the proxy closes it (at least `1s`). |
| `proxy.upstreamCA.existingSecret` / `existingSecretKey` | `""` / `ca.crt` | A Secret with extra root certificates the proxy trusts: a forge with a private CA. |
| `proxy.service.annotations` / `labels` | `{}` | Metadata of the kojo-proxy Service (the proxy port). |
| `proxy.resources` | `{}` | kojo-proxy container resources. |
| `proxy.podAnnotations` / `podLabels` | `{}` | kojo-proxy pod metadata. |
| `proxy.nodeSelector` / `tolerations` / `affinity` | `{}` / `[]` / `{}` | kojo-proxy scheduling. `affinity` replaces the `podAntiAffinity` preset. |
| `proxy.priorityClassName` | `""` | kojo-proxy PriorityClass. Empty uses `priorityClassName`. |
| `proxy.extraEnv` | `[]` | Extra environment variables of kojo-proxy. |
| `agentSandbox.install` | `false` | Install Agent Sandbox (CRDs and controller) with the release. |
| `agentSandbox.version` | `v1.0.12` | The release the chart vendors. Not a switch. |
| `agentSandbox.keepCRDs` | `true` | Keep the CRDs on `helm uninstall`. |
| `rbac.create` | `true` | Create the Role and RoleBinding of the k8s driver. |
| `rbac.clusterRole` | `true` | Create the ClusterRole that reads RuntimeClasses. |
| `rbac.controllerVersion` | `false` | Let kōjō read the Agent Sandbox controller's Deployment, so doctor names its version. Always on with `agentSandbox.install`. |
| `networkPolicy.enabled` | `false` | NetworkPolicies for the kōjō, kojo-proxy and Postgres pods. |
| `networkPolicy.ingressFrom` | `[]` | Peers allowed to kōjō's HTTP port. Empty allows any peer. |
| `networkPolicy.metricsFrom` | `[]` | Peers allowed to kōjō's metrics port (9090), such as your Prometheus's namespace. Empty allows no peer. |
| `networkPolicy.egress` | `[]` | Egress rules of the kōjō pods. Empty allows all egress. |
| `networkPolicy.sandboxEgress.enabled` | `true` | The lock-down of the sandbox pods. |
| `networkPolicy.sandboxEgress.dns.enabled` | `false` | Let sandboxes reach DNS: only for a kōjō outside the cluster, which cannot resolve the proxy's name. |
| `networkPolicy.sandboxEgress.dns.peers` | `kube-dns` in `kube-system` | Where DNS runs. |
| `networkPolicy.sandboxEgress.ingressFrom` | `[]` | Peers allowed to reach sandboxes. Empty denies all ingress. |
| `networkPolicy.sandboxEgress.extraEgress` | `[]` | Extra egress rules of sandboxes. They bypass the proxy. |
| `networkPolicy.cilium.enabled` | `false` | Also create the equivalent CiliumNetworkPolicy. |
| `networkPolicy.cilium.dnsPatterns` | `["*"]` | Names a sandbox may resolve, with DNS on. |
| `networkPolicy.cilium.dnsEndpointLabels` | `kube-dns` in `kube-system` | Labels of the DNS pods, for Cilium. |
| `service.type` | `ClusterIP` | Service type. |
| `service.port` | `8080` | Service port. The container listens on 8080. |
| `service.nodePort` | unset | nodePort, for NodePort and LoadBalancer. |
| `service.annotations` / `service.labels` | `{}` | Service metadata. |
| `service.externalTrafficPolicy` | `""` | `Cluster` or `Local`, for NodePort and LoadBalancer. |
| `service.loadBalancerSourceRanges` | `[]` | Client CIDRs allowed through a LoadBalancer. |
| `ingress.enabled` | `false` | Create an Ingress. |
| `ingress.className` | `""` | IngressClass. |
| `ingress.annotations` | `{}` | Ingress annotations. |
| `ingress.hosts` | `[]` | `[{host, paths: [{path, pathType}]}]`. Empty routes every host to `/`. |
| `ingress.tls` | `[]` | Ingress TLS blocks. |
| `gatewayAPI.enabled` | `false` | Create a Gateway API HTTPRoute. |
| `gatewayAPI.parentRefs` | `[]` | The Gateways to attach to. Required when enabled. |
| `gatewayAPI.hostnames` | `[]` | Hostnames. |
| `gatewayAPI.annotations` / `gatewayAPI.labels` | `{}` | HTTPRoute metadata. |
| `gatewayAPI.matches` | `[{path: {type: PathPrefix, value: /}}]` | Rule matches. |
| `gatewayAPI.filters` | `[]` | Rule filters. |
| `gatewayAPI.timeouts` | `{}` | Rule timeouts, such as `{request: "0s"}` for MCP streams. |
| `pdb.enabled` | `true` | Create a PodDisruptionBudget for the kōjō pods. |
| `pdb.minAvailable` | `1` | Pods kept available. |
| `pdb.maxUnavailable` | unset | When set, it is used instead of `minAvailable`. |
| `serviceMonitor.enabled` | `false` | Create a ServiceMonitor for `/metrics`. |
| `serviceMonitor.labels` | `{}` | Labels your Prometheus selects ServiceMonitors by. |
| `serviceMonitor.interval` / `scrapeTimeout` | `30s` / `10s` | Scrape settings. |
| `serviceMonitor.relabelings` / `metricRelabelings` | `[]` | Relabeling rules. |
| `podAntiAffinity` | `soft` | `soft`, `hard` or `""`: spread the kōjō pods over nodes. |
| `securityContext` | read-only root, non-root, no privilege escalation, `drop: [ALL]` | Container securityContext of kōjō and kojo-proxy. |
| `podSecurityContext` | uid/gid/fsGroup 65532, `runAsNonRoot`, `RuntimeDefault` seccomp | Pod securityContext of kōjō and kojo-proxy. |
| `serviceAccount.create` | `true` | Create a ServiceAccount. |
| `serviceAccount.name` | `""` | Its name. Empty means the full name. |
| `serviceAccount.annotations` | `{}` | Its annotations (workload identity, IRSA). |
| `serviceAccount.automount` | `true` | Mount its token in the kōjō pods. The k8s driver needs it. |
| `podAnnotations` / `podLabels` | `{}` | kōjō pod metadata. |
| `resources` | `{}` | kōjō container resources. |
| `nodeSelector` / `tolerations` / `affinity` | `{}` / `[]` / `{}` | Scheduling. |
| `topologySpreadConstraints` | `[]` | Spread constraints. |
| `priorityClassName` | `""` | PriorityClass. |
| `terminationGracePeriodSeconds` | `60` | Time a pod gets to stop. |
| `imagePullSecrets` | `[]` | Registry pull secrets. |
| `extraArgs` | `[]` | Arguments after `serve -f /etc/kojo/kojo.yaml`. |
| `extraEnv` | `[]` | More environment for the kōjō container. |
| `extraEnvFrom` | `[]` | More `envFrom` sources for the kōjō container (not kojo-proxy). |
| `extraVolumes` / `extraVolumeMounts` | `[]` | More volumes for the kōjō pods. |
| `livenessProbe` / `readinessProbe` / `startupProbe` | `/healthz`, `/readyz`, `/healthz` on `http` | Probes. |
| `lifecycle` | `{}` | Lifecycle hooks, such as `{preStop: {sleep: {seconds: 5}}}`. The image has no shell. |
| `tests.image.repository` / `tag` / `pullPolicy` | `curlimages/curl` / `8.23.0` / `IfNotPresent` | Image of the `helm test` pod. It curls `/healthz` and `/readyz` on kōjō and `/readyz` on a proxy replica's admin port. |
| `nameOverride` / `fullnameOverride` | `""` | Name overrides. |

`values.schema.json` validates every value and rejects unknown keys, so a typo fails the install instead of being ignored. `config` is the exception: kōjō validates it at startup against its own schema. The chart also fails on settings that contradict each other, with a message that says which: the bundled Postgres together with an external database, no database at all, more than one replica without a session secret, the k8s driver without the proxy or without a ServiceAccount token, the fake driver outside development mode, and a `config` that sets a key the chart owns.

## Testing the chart

- `make helm-lint` runs `helm lint --strict` with the defaults, each `ci/*-values.yaml` and each `ci/render/*-values.yaml`, checks that the vendored Agent Sandbox manifest is the release pinned in `test/kind/versions.env`, and has the `kojo` binary validate the `kojo.yaml` each of them renders (`scripts/helm-config-check.sh`), so the chart cannot drift from the config the binary accepts. Last it runs `go test ./test/chart/`, which renders the chart and checks the proxy's objects: the replicas, the headless admin Service, the readiness probe, the PodDisruptionBudget, the shared CA and the network policy.
- `make helm-test` runs `scripts/helm-test.sh`. It builds `ghcr.io/xavidop/kojo:ci` from the repository, loads it into the kind cluster `kojo-ct`, applies the vendored Agent Sandbox release, and runs `ct lint` and `ct install` from the chart-testing image. `ct install` installs once per `ci/*-values.yaml`, runs `helm test`, and deletes the release.
- `make dev-kind` is the full local stack: a kind cluster with Cilium and gVisor, and this chart installed from the working tree.

The Helm workflow (`.github/workflows/helm.yml`) runs the same checks on every change to the chart.
