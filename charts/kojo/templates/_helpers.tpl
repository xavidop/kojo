{{/*
The chart name.
*/}}
{{- define "kojo.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
The full name, truncated to 63 characters (a DNS label).
*/}}
{{- define "kojo.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
A suffixed name (<fullname>-<suffix>) that still fits in 63 characters.
Call it with (dict "root" $ "suffix" "proxy").
*/}}
{{- define "kojo.componentName" -}}
{{- $max := int (sub 62 (len .suffix)) }}
{{- printf "%s-%s" (include "kojo.fullname" .root | trunc $max | trimSuffix "-") .suffix }}
{{- end }}

{{- define "kojo.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels. The component label is added by each object.
*/}}
{{- define "kojo.labels" -}}
helm.sh/chart: {{ include "kojo.chart" . }}
{{ include "kojo.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "kojo.selectorLabels" -}}
app.kubernetes.io/name: {{ include "kojo.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Selector of the kōjō pods (`kojo serve`).
*/}}
{{- define "kojo.serverSelectorLabels" -}}
{{ include "kojo.selectorLabels" . }}
app.kubernetes.io/component: server
{{- end }}

{{/*
Selector of the kojo-proxy pods (`kojo proxy`). The sandbox egress policies
allow sandboxes to reach exactly these pods.
*/}}
{{- define "kojo.proxySelectorLabels" -}}
{{ include "kojo.selectorLabels" . }}
app.kubernetes.io/component: proxy
{{- end }}

{{- define "kojo.postgresqlSelectorLabels" -}}
{{ include "kojo.selectorLabels" . }}
app.kubernetes.io/component: postgresql
{{- end }}

{{- define "kojo.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "kojo.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "kojo.image" -}}
{{- if .Values.image.digest }}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest }}
{{- else }}
{{- printf "%s:%s" .Values.image.repository (toString (.Values.image.tag | default .Chart.AppVersion)) }}
{{- end }}
{{- end }}

{{/*
The bundled Postgres image: repository:tag, with @digest when one is set.
*/}}
{{- define "kojo.postgresqlImage" -}}
{{- $i := .Values.postgresql.image }}
{{- printf "%s:%s" $i.repository (toString $i.tag) }}{{ with $i.digest }}@{{ . }}{{ end }}
{{- end }}

{{- define "kojo.proxyConfigMapName" -}}
{{- include "kojo.componentName" (dict "root" . "suffix" "proxy-config") }}
{{- end }}

{{- define "kojo.configMapName" -}}
{{- if .Values.existingConfigMap }}
{{- .Values.existingConfigMap }}
{{- else }}
{{- include "kojo.componentName" (dict "root" . "suffix" "config") }}
{{- end }}
{{- end }}

{{/* secrets.create */}}
{{- define "kojo.secretName" -}}
{{- include "kojo.componentName" (dict "root" . "suffix" "secrets") }}
{{- end }}

{{/* What the chart generates once: session secret, bootstrap token, proxy admin token, secrets key. */}}
{{- define "kojo.generatedSecretName" -}}
{{- include "kojo.componentName" (dict "root" . "suffix" "generated") }}
{{- end }}

{{/* database.externalUrl */}}
{{- define "kojo.databaseSecretName" -}}
{{- include "kojo.componentName" (dict "root" . "suffix" "database") }}
{{- end }}

{{- define "kojo.postgresqlName" -}}
{{- include "kojo.componentName" (dict "root" . "suffix" "postgresql") }}
{{- end }}

{{- define "kojo.postgresqlSecretName" -}}
{{- .Values.postgresql.auth.existingSecret | default (include "kojo.postgresqlName" .) }}
{{- end }}

{{- define "kojo.proxyName" -}}
{{- include "kojo.componentName" (dict "root" . "suffix" "proxy") }}
{{- end }}

{{/*
The headless Service of the proxy's admin port: one address per replica,
ready or not, so kōjō finds a new replica and sends it the policies before
it takes sandbox traffic.
*/}}
{{- define "kojo.proxyAdminName" -}}
{{- include "kojo.componentName" (dict "root" . "suffix" "proxy-admin") }}
{{- end }}

{{- define "kojo.proxyCASecretName" -}}
{{- .Values.proxy.ca.existingSecret | default (include "kojo.componentName" (dict "root" . "suffix" "proxy-ca")) }}
{{- end }}

{{- define "kojo.proxyAdminTokenSecretName" -}}
{{- .Values.proxy.adminToken.existingSecret | default (include "kojo.generatedSecretName" .) }}
{{- end }}

{{- define "kojo.proxyAdminTokenSecretKey" -}}
{{- if .Values.proxy.adminToken.existingSecret }}
{{- .Values.proxy.adminToken.existingSecretKey }}
{{- else -}}
KOJO_PROXY_ADMIN_TOKEN
{{- end }}
{{- end }}

{{/*
The namespace sandboxes run in.
*/}}
{{- define "kojo.sandboxNamespace" -}}
{{- .Values.sandbox.namespace | default (printf "%s-sandboxes" .Release.Namespace | trunc 63 | trimSuffix "-") }}
{{- end }}

{{/*
The Pod Security level of the sandbox namespace. restricted is out of
reach: it needs runAsNonRoot, and the workspace's init container runs as root
(it opens the fresh volume to the image's user) as do most kit images.
baseline refuses privileged containers, which a kit that needs Docker runs on
Kata (inside the pod's own VM), so a Kata RuntimeClass gets privileged and the
admission policy (sandbox-admission.yaml) keeps the rest of baseline.
*/}}
{{- define "kojo.sandboxPodSecurity" -}}
{{- .Values.sandbox.podSecurity | default (ternary "privileged" "baseline" (hasPrefix "kata" .Values.sandbox.runtimeClassName)) }}
{{- end }}

{{/*
kojo-proxy as sandboxes reach it, and its admin API as kōjō reaches it: the
headless Service, whose name resolves to every replica. <name>.<namespace>.svc
resolves from every namespace through the pods' DNS search path, whatever the
cluster domain is.
*/}}
{{- define "kojo.proxyAdvertiseURL" -}}
{{- if .Values.proxy.advertiseURL }}
{{- .Values.proxy.advertiseURL }}
{{- else }}
{{- printf "http://%s.%s.svc:3128" (include "kojo.proxyName" .) .Release.Namespace }}
{{- end }}
{{- end }}

{{- define "kojo.proxyAdminURL" -}}
{{- printf "http://%s.%s.svc:3129" (include "kojo.proxyAdminName" .) .Release.Namespace }}
{{- end }}

{{/*
The default server.public_url: the first Ingress host, else the first
HTTPRoute hostname, else the Service's in-cluster address.
*/}}
{{- define "kojo.publicURL" -}}
{{- $host := "" }}
{{- if and .Values.ingress.enabled .Values.ingress.hosts }}
{{- $host = (first .Values.ingress.hosts).host | default "" }}
{{- end }}
{{- if $host }}
{{- printf "%s://%s" (ternary "https" "http" (not (empty .Values.ingress.tls))) $host }}
{{- else if and .Values.gatewayAPI.enabled .Values.gatewayAPI.hostnames }}
{{- printf "https://%s" (first .Values.gatewayAPI.hostnames) }}
{{- else }}
{{- printf "http://%s.%s.svc:%d" (include "kojo.fullname" .) .Release.Namespace (int .Values.service.port) }}
{{- end }}
{{- end }}

{{/*
`config` as JSON ({} when it is empty or not a mapping).
*/}}
{{- define "kojo.userConfig" -}}
{{- if kindIs "map" .Values.config }}
{{- .Values.config | toJson }}
{{- else }}
{{- dict | toJson }}
{{- end }}
{{- end }}

{{/*
The mapping at a dotted path of a mapping, as JSON ({} when the path is absent
or is not a mapping). Call it with (dict "map" $m "path" "server.auth").
*/}}
{{- define "kojo.mapAt" -}}
{{- $cur := .map }}
{{- range (splitList "." .path) }}
{{- if and (kindIs "map" $cur) (hasKey $cur .) }}
{{- $cur = get $cur . }}
{{- else }}
{{- $cur = dict }}
{{- end }}
{{- end }}
{{- if kindIs "map" $cur }}
{{- $cur | toJson }}
{{- else }}
{{- dict | toJson }}
{{- end }}
{{- end }}

{{/*
True when the chart adds the bootstrap API token to the config: it is enabled
and `config` names no sign-in method of its own.
*/}}
{{- define "kojo.usesBootstrapToken" -}}
{{- if .Values.auth.bootstrapToken.enabled }}
{{- $auth := include "kojo.mapAt" (dict "map" (include "kojo.userConfig" . | fromJson) "path" "server.auth") | fromJson }}
{{- if not (or (get $auth "oidc") (get $auth "tokens")) }}true{{ end }}
{{- end }}
{{- end }}

{{/*
The keys of kojo.yaml the chart owns: they must agree with the objects it
creates (ports, Services, Secrets, RBAC), so they come from the chart's own
values and `config` may not set them.
*/}}
{{- define "kojo.ownedConfig" -}}
server:
  listen: ":8080"
  metrics_listen: ":9090"
  network_policy: {{ .Values.networkPolicy.enabled }}
database:
  url: ${DATABASE_URL}
sandbox:
  driver: {{ .Values.sandbox.driver }}
  {{- if eq .Values.sandbox.driver "k8s" }}
  k8s:
    namespace: {{ include "kojo.sandboxNamespace" . }}
    runtime_class: {{ .Values.sandbox.runtimeClassName }}
    proxy_image: {{ include "kojo.image" . }}
  {{- end }}
  {{- if .Values.proxy.enabled }}
  proxy:
    mode: remote
    listen: ":3128"
    admin_listen: ":3129"
    advertise_url: {{ include "kojo.proxyAdvertiseURL" . }}
    admin_url: {{ include "kojo.proxyAdminURL" . }}
    admin_discovery: dns
    admin_token: ${KOJO_PROXY_ADMIN_TOKEN}
    sync_timeout: {{ .Values.proxy.syncTimeout }}
    ca_cert_file: /var/run/kojo/proxy-ca/tls.crt
    ca_key_file: /var/run/kojo/proxy-ca/tls.key
    allow_private: {{ .Values.proxy.allowPrivate }}
    private_hosts: {{ .Values.proxy.privateHosts | toJson }}
    max_conns_per_sandbox: {{ .Values.proxy.maxConnsPerSandbox }}
    idle_timeout: {{ .Values.proxy.idleTimeout }}
    {{- if .Values.proxy.upstreamCA.existingSecret }}
    upstream_ca_file: /var/run/kojo/upstream-ca/{{ .Values.proxy.upstreamCA.existingSecretKey }}
    {{- end }}
  {{- end }}
{{- end }}

{{/*
The chart's defaults for kojo.yaml, which `config` overrides: a public URL,
the generated session secret, the bootstrap token, the two model tiers the
built-in skills need and spend caps. The tiers carry no price (kōjō ships no
price table): set `config.models.tiers.<tier>.price` for the caps to bound
anything, as `kojo doctor` says. secrets.key reads KOJO_SECRETS_KEY with an
empty default, whether or not the chart generates the variable: without
secretsKey.generate it can come from secrets.existingSecret, and kōjō starts
without a key when nothing sets it.
*/}}
{{- define "kojo.defaultConfig" -}}
{{- $bootstrap := include "kojo.usesBootstrapToken" . }}
server:
  public_url: {{ include "kojo.publicURL" . }}
  {{- if or .Values.auth.sessionSecret.generate $bootstrap }}
  auth:
    {{- if .Values.auth.sessionSecret.generate }}
    session_secret: ${KOJO_SESSION_SECRET}
    {{- end }}
    {{- if $bootstrap }}
    tokens:
      - name: bootstrap
        token: ${KOJO_BOOTSTRAP_TOKEN}
        role: admin
    {{- end }}
  {{- end }}
secrets:
  key: ${KOJO_SECRETS_KEY:-}
models:
  gateway: embedded
  tiers:
    fast:
      provider: anthropic
      model: claude-haiku-5-5
    strong:
      provider: anthropic
      model: claude-opus-5-5
  budgets:
    per_session_usd: 10
    per_day_usd: 200
{{- end }}

{{/*
kojo.yaml as a dict (JSON): defaults, then `config`, then the owned keys.
Empty for existingConfigMap, which the chart cannot read.
*/}}
{{- define "kojo.configDict" -}}
{{- if .Values.existingConfigMap }}
{{- dict | toJson }}
{{- else }}
{{- $defaults := include "kojo.defaultConfig" . | fromYaml }}
{{- $user := include "kojo.userConfig" . | fromJson }}
{{- $owned := include "kojo.ownedConfig" . | fromYaml }}
{{- mergeOverwrite $defaults $user $owned | toJson }}
{{- end }}
{{- end }}

{{/*
kojo.yaml as text. A value that is exactly one ${NAME} reference is put in
double quotes: kōjō substitutes the variable before it parses the YAML, and
the quotes keep a value with a `#`, a `: ` or a leading `*` a plain string.
*/}}
{{- define "kojo.configYaml" -}}
{{- $yaml := include "kojo.configDict" . | fromJson | toYaml }}
{{- regexReplaceAll "(?m)(: |- )(\\$\\{[A-Za-z_][A-Za-z0-9_]*(?::-[^}\"]*)?\\})$" $yaml "${1}\"${2}\"" }}
{{- end }}

{{/*
kojo-proxy's own kojo.yaml: the chart's sandbox.proxy section and nothing
else, so the proxy pods need none of kōjō's credentials (`kojo proxy` reads
that section alone). admin_url and admin_discovery are where kōjō finds the
replicas, which the proxy itself does not need. It comes from the chart's
values whatever existingConfigMap says.
*/}}
{{- define "kojo.proxyConfigYaml" -}}
{{- $owned := include "kojo.ownedConfig" . | fromYaml }}
{{- $proxy := include "kojo.mapAt" (dict "map" $owned "path" "sandbox.proxy") | fromJson }}
{{- $proxy = omit $proxy "admin_url" "admin_discovery" }}
{{- $yaml := dict "sandbox" (dict "proxy" $proxy) | toYaml }}
{{- regexReplaceAll "(?m)(: |- )(\\$\\{[A-Za-z_][A-Za-z0-9_]*(?::-[^}\"]*)?\\})$" $yaml "${1}\"${2}\"" }}
{{- end }}

{{/*
The dotted paths `config` sets although the chart owns them, one per line.
Call it with (dict "owned" $owned "user" $user "prefix" "").
*/}}
{{- define "kojo.ownedConflicts" -}}
{{- $user := .user }}
{{- $prefix := .prefix }}
{{- range $key, $value := .owned }}
{{- if and (kindIs "map" $user) (hasKey $user $key) }}
{{- $path := printf "%s%s" $prefix $key }}
{{- if kindIs "map" $value }}
{{- include "kojo.ownedConflicts" (dict "owned" $value "user" (get $user $key) "prefix" (printf "%s." $path)) }}
{{- else }}
{{ $path }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Environment variables of the kōjō containers. kōjō refuses a file that names
a variable which is not set. KOJO_POSTGRES_PASSWORD comes before DATABASE_URL,
which expands it. kojo-proxy gets none of these but the admin token: it has a
kojo.yaml of its own (kojo.proxyConfigYaml).
*/}}
{{- define "kojo.env" -}}
{{- if .Values.postgresql.enabled }}
- name: KOJO_POSTGRES_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ include "kojo.postgresqlSecretName" . }}
      key: password
- name: DATABASE_URL
  value: {{ printf "postgres://%s:$(KOJO_POSTGRES_PASSWORD)@%s:5432/%s?sslmode=disable" .Values.postgresql.auth.username (include "kojo.postgresqlName" .) .Values.postgresql.auth.database | quote }}
{{- else if .Values.database.existingSecret }}
- name: DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ .Values.database.existingSecret }}
      key: {{ .Values.database.existingSecretKey }}
{{- else if .Values.database.externalUrl }}
- name: DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ include "kojo.databaseSecretName" . }}
      key: DATABASE_URL
{{- end }}
{{- if .Values.auth.sessionSecret.generate }}
- name: KOJO_SESSION_SECRET
  valueFrom:
    secretKeyRef:
      name: {{ include "kojo.generatedSecretName" . }}
      key: KOJO_SESSION_SECRET
{{- end }}
{{- if .Values.auth.bootstrapToken.enabled }}
- name: KOJO_BOOTSTRAP_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ include "kojo.generatedSecretName" . }}
      key: KOJO_BOOTSTRAP_TOKEN
{{- end }}
{{- if .Values.secretsKey.generate }}
- name: KOJO_SECRETS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ include "kojo.generatedSecretName" . }}
      key: KOJO_SECRETS_KEY
{{- end }}
{{- if .Values.proxy.enabled }}
- name: KOJO_PROXY_ADMIN_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ include "kojo.proxyAdminTokenSecretName" . }}
      key: {{ include "kojo.proxyAdminTokenSecretKey" . }}
- name: KOJO_PROXY_ADVERTISE_URL
  value: {{ include "kojo.proxyAdvertiseURL" . | quote }}
- name: KOJO_PROXY_ADMIN_URL
  value: {{ include "kojo.proxyAdminURL" . | quote }}
{{- end }}
- name: KOJO_SANDBOX_NAMESPACE
  value: {{ include "kojo.sandboxNamespace" . | quote }}
{{- end }}

{{/*
envFrom of the kōjō containers: the user's secrets. kojo-proxy gets none.
*/}}
{{- define "kojo.envFrom" -}}
{{- if .Values.secrets.create }}
- secretRef:
    name: {{ include "kojo.secretName" . }}
{{- end }}
{{- with .Values.secrets.existingSecret }}
- secretRef:
    name: {{ . }}
{{- end }}
{{- with .Values.extraEnvFrom }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{/*
Affinity of the kōjō pods: `affinity` as given, else the podAntiAffinity preset.
*/}}
{{- define "kojo.affinity" -}}
{{- if .Values.affinity }}
{{- toYaml .Values.affinity }}
{{- else if eq .Values.podAntiAffinity "hard" }}
podAntiAffinity:
  requiredDuringSchedulingIgnoredDuringExecution:
    - topologyKey: kubernetes.io/hostname
      labelSelector:
        matchLabels:
          {{- include "kojo.serverSelectorLabels" . | nindent 10 }}
{{- else if eq .Values.podAntiAffinity "soft" }}
podAntiAffinity:
  preferredDuringSchedulingIgnoredDuringExecution:
    - weight: 100
      podAffinityTerm:
        topologyKey: kubernetes.io/hostname
        labelSelector:
          matchLabels:
            {{- include "kojo.serverSelectorLabels" . | nindent 12 }}
{{- end }}
{{- end }}

{{/*
Affinity of the kojo-proxy pods: `proxy.affinity` as given, else the
proxy.podAntiAffinity preset.
*/}}
{{- define "kojo.proxyAffinity" -}}
{{- if .Values.proxy.affinity }}
{{- toYaml .Values.proxy.affinity }}
{{- else if eq .Values.proxy.podAntiAffinity "hard" }}
podAntiAffinity:
  requiredDuringSchedulingIgnoredDuringExecution:
    - topologyKey: kubernetes.io/hostname
      labelSelector:
        matchLabels:
          {{- include "kojo.proxySelectorLabels" . | nindent 10 }}
{{- else if eq .Values.proxy.podAntiAffinity "soft" }}
podAntiAffinity:
  preferredDuringSchedulingIgnoredDuringExecution:
    - weight: 100
      podAffinityTerm:
        topologyKey: kubernetes.io/hostname
        labelSelector:
          matchLabels:
            {{- include "kojo.proxySelectorLabels" . | nindent 12 }}
{{- end }}
{{- end }}

{{/*
Fails on values that would render a broken release.
*/}}
{{- define "kojo.validate" -}}
{{- $v := .Values }}
{{- $k8s := eq $v.sandbox.driver "k8s" }}

{{- /* The database: exactly one source. */}}
{{- if and $v.database.externalUrl $v.database.existingSecret }}
{{- fail "database.externalUrl and database.existingSecret are both set: use one of them" }}
{{- end }}
{{- $external := or $v.database.externalUrl $v.database.existingSecret }}
{{- if and $v.postgresql.enabled $external }}
{{- fail "postgresql.enabled (the bundled Postgres) and an external database (database.externalUrl or database.existingSecret) are both set: set postgresql.enabled=false to use the external one" }}
{{- end }}
{{- if not (or $v.postgresql.enabled $external $v.existingConfigMap) }}
{{- fail "there is no database: set database.externalUrl or database.existingSecret, or keep postgresql.enabled=true" }}
{{- end }}
{{- if and $v.postgresql.auth.password $v.postgresql.auth.existingSecret }}
{{- fail "postgresql.auth.password and postgresql.auth.existingSecret are both set: use one of them" }}
{{- end }}

{{- /* The secrets key: one source. The generated key reaches the pods as an
env entry, which wins over the envFrom that loads secrets.create, so a key
there would be ignored without a word. */}}
{{- if and $v.secretsKey.generate (kindIs "map" $v.secrets.create) (hasKey $v.secrets.create "KOJO_SECRETS_KEY") }}
{{- fail "secrets.create holds KOJO_SECRETS_KEY while secretsKey.generate is true: the pods would get the generated key, not yours. To use yours, set secretsKey.generate=false; to keep the generated one, remove KOJO_SECRETS_KEY from secrets.create" }}
{{- end }}

{{- /* The sandbox driver and what it needs. */}}
{{- if and $k8s (not $v.proxy.enabled) }}
{{- fail "sandbox.driver is k8s but proxy.enabled is false: sandboxes reach the network only through kojo-proxy, so the k8s driver needs it" }}
{{- end }}
{{- if eq $v.sandbox.driver "e2b" }}
{{- if not $v.proxy.enabled }}
{{- fail "sandbox.driver is e2b but proxy.enabled is false: sandboxes reach the network only through kojo-proxy, so the e2b driver needs it" }}
{{- end }}
{{- if not $v.proxy.advertiseURL }}
{{- fail "sandbox.driver is e2b but proxy.advertiseURL is empty: the sandboxes run at the service, outside the cluster, and need the address under which they reach kojo-proxy (http://host:3128, see proxy.external)" }}
{{- end }}
{{- end }}
{{- if and $v.proxy.external.enabled (not $v.proxy.enabled) }}
{{- fail "proxy.external.enabled exposes kojo-proxy, but proxy.enabled is false" }}
{{- end }}
{{- if and $k8s (eq (include "kojo.sandboxNamespace" .) .Release.Namespace) }}
{{- fail (printf "sandbox.namespace is %s, the release namespace: kōjō's Role there would let it run commands in its own pods, kojo-proxy's and Postgres's. Leave sandbox.namespace empty (the chart then creates %s) or name another namespace" .Release.Namespace (printf "%s-sandboxes" .Release.Namespace | trunc 63 | trimSuffix "-")) }}
{{- end }}
{{- if and $v.agentSandbox.install (not $k8s) }}
{{- fail (printf "agentSandbox.install is true but sandbox.driver is %s: only the k8s driver uses Agent Sandbox" $v.sandbox.driver) }}
{{- end }}
{{- $vendored := .Files.Get "files/agent-sandbox/VERSION" | splitList "\n" | first | trim }}
{{- if ne $vendored $v.agentSandbox.version }}
{{- fail (printf "agentSandbox.version is %s, but this chart vendors and is tested with Agent Sandbox %s: the value is not a switch" $v.agentSandbox.version $vendored) }}
{{- end }}

{{- /* Traffic. */}}
{{- if and $v.gatewayAPI.enabled (not $v.gatewayAPI.parentRefs) }}
{{- fail "gatewayAPI.enabled needs gatewayAPI.parentRefs: the Gateways the HTTPRoute attaches to" }}
{{- end }}
{{- if and $v.networkPolicy.cilium.enabled (not (and $k8s $v.networkPolicy.sandboxEgress.enabled)) }}
{{- fail "networkPolicy.cilium.enabled adds the CiliumNetworkPolicy twin of the sandbox egress policy: it needs sandbox.driver=k8s and networkPolicy.sandboxEgress.enabled=true" }}
{{- end }}

{{- /* kojo.yaml, when the chart renders it. */}}
{{- if not $v.existingConfigMap }}
{{- $user := include "kojo.userConfig" . | fromJson }}
{{- $owned := include "kojo.ownedConfig" . | fromYaml }}
{{- $conflicts := include "kojo.ownedConflicts" (dict "owned" $owned "user" $user "prefix" "") | trim }}
{{- if $conflicts }}
{{- fail (printf "config sets keys the chart owns: %s. Remove them from config and use the chart's values instead: sandbox.driver, sandbox.namespace and sandbox.runtimeClassName for sandbox.*, proxy.* for sandbox.proxy.*, database.* or postgresql.* for database.url (server.listen is always :8080 and server.metrics_listen :9090), networkPolicy.enabled for server.network_policy" (splitList "\n" $conflicts | join ", ")) }}
{{- end }}
{{- $cfg := include "kojo.configDict" . | fromJson }}
{{- $dev := get $cfg "dev" | default false }}
{{- $auth := include "kojo.mapAt" (dict "map" $cfg "path" "server.auth") | fromJson }}
{{- if and (eq $v.sandbox.driver "fake") (not $dev) }}
{{- fail "sandbox.driver is fake, which isolates nothing: it needs config.dev=true" }}
{{- end }}
{{- if and (gt (int $v.replicaCount) 1) (not (get $auth "session_secret")) }}
{{- fail (printf "replicaCount is %d but there is no session secret: each replica would sign the dashboard's cookies with a key of its own. Keep auth.sessionSecret.generate=true, or set config.server.auth.session_secret to a ${NAME} from your Secret" (int $v.replicaCount)) }}
{{- end }}
{{- if not (or $dev (get $auth "oidc") (get $auth "tokens")) }}
{{- fail "there is no sign-in method: config.server.auth sets neither oidc nor tokens and auth.bootstrapToken.enabled is false, so kōjō would refuse to start" }}
{{- end }}
{{- $kubeconfig := get (include "kojo.mapAt" (dict "map" $cfg "path" "sandbox.k8s") | fromJson) "kubeconfig" }}
{{- if and $k8s (not $v.serviceAccount.automount) (not $kubeconfig) }}
{{- fail "sandbox.driver is k8s but serviceAccount.automount is false: the driver calls the Kubernetes API with the pod's ServiceAccount token" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Warnings for NOTES.txt, one per line.
*/}}
{{- define "kojo.warnings" -}}
{{- $v := .Values }}
{{- $k8s := eq $v.sandbox.driver "k8s" }}
{{- if and $v.existingConfigMap $v.config }}
- config is ignored because existingConfigMap is set.
{{- end }}
{{- if and $k8s (not $v.agentSandbox.install) (not (.Capabilities.APIVersions.Has "extensions.agents.x-k8s.io/v1beta1")) }}
- The cluster does not serve extensions.agents.x-k8s.io/v1beta1: Agent Sandbox {{ $v.agentSandbox.version }} is not installed. Install it, or set agentSandbox.install=true. Until then no session can start a sandbox.
{{- end }}
{{- if and $k8s (not $v.networkPolicy.sandboxEgress.enabled) }}
- networkPolicy.sandboxEgress.enabled is false: nothing stops a sandbox from reaching the network without kojo-proxy, and kojo doctor reports egress as not enforced.
{{- end }}
{{- if and $k8s (not $v.rbac.create) }}
- rbac.create is false: bind the ServiceAccount {{ include "kojo.serviceAccountName" . }} to the permissions the chart README lists, in namespace {{ include "kojo.sandboxNamespace" . }}.
{{- end }}
{{- if and $k8s $v.sandbox.admissionPolicy.enabled (not (.Capabilities.APIVersions.Has "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy")) }}
- The cluster does not serve ValidatingAdmissionPolicy (admissionregistration.k8s.io/v1, Kubernetes 1.30 and later), so the sandbox namespace has no admission policy: Pod Security's {{ include "kojo.sandboxPodSecurity" . }} level is all that checks the sandbox pods. With helm template, pass --api-versions admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy.
{{- end }}
{{- if $k8s }}
{{- $sandboxNS := include "kojo.sandboxNamespace" . }}
{{- if $v.sandbox.namespace }}
{{- $named := lookup "v1" "Namespace" "" $sandboxNS }}
{{- if and $named (not (dig "metadata" "labels" "pod-security.kubernetes.io/enforce" "" $named)) }}
- Namespace {{ $sandboxNS }} has no pod-security.kubernetes.io/enforce label, so Pod Security checks nothing there. Label it: kubectl label namespace {{ $sandboxNS }} pod-security.kubernetes.io/enforce={{ include "kojo.sandboxPodSecurity" . }}
{{- end }}
{{- end }}
{{- if .Capabilities.APIVersions.Has "extensions.agents.x-k8s.io/v1beta1" }}
{{- $left := lookup "extensions.agents.x-k8s.io/v1beta1" "SandboxClaim" .Release.Namespace "" }}
{{- $pools := lookup "extensions.agents.x-k8s.io/v1beta1" "SandboxWarmPool" .Release.Namespace "" }}
{{- if or (dig "items" list $left) (dig "items" list $pools) }}
- Sandboxes now run in namespace {{ $sandboxNS }}. Namespace {{ .Release.Namespace }} still holds sandbox claims or warm pools from before, which kōjō no longer manages (its egress policy stays there until they are gone). Delete them once no session uses them: kubectl -n {{ .Release.Namespace }} delete sandboxclaims,sandboxwarmpools,sandboxtemplates,configmaps -l app.kubernetes.io/managed-by=kojo
{{- end }}
{{- end }}
{{- end }}
{{- if and $v.networkPolicy.enabled $v.serviceMonitor.enabled (not $v.networkPolicy.metricsFrom) }}
- serviceMonitor.enabled with an empty networkPolicy.metricsFrom: the NetworkPolicy lets no pod reach the metrics port, Prometheus included. Name Prometheus's namespace or pods in networkPolicy.metricsFrom.
{{- end }}
{{- if and $v.pdb.enabled (lt (int $v.replicaCount) 2) }}
- pdb is enabled with replicaCount {{ int $v.replicaCount }}: it blocks node drains until there are more replicas.
{{- end }}
{{- if and $v.proxy.enabled (lt (int $v.proxy.replicaCount) 2) }}
- proxy.replicaCount is {{ int $v.proxy.replicaCount }}: while that kojo-proxy pod restarts, sandboxes cannot reach the network.{{ if $v.proxy.pdb.enabled }} Its PodDisruptionBudget blocks node drains until there are more replicas.{{ end }}
{{- end }}

{{- if and $v.postgresql.enabled (not $v.postgresql.persistence.enabled) }}
- The bundled Postgres keeps its data in an emptyDir: every session, skill and setting is lost when its pod restarts.
{{- end }}
{{- if include "kojo.usesBootstrapToken" . }}
- kōjō has no sign-in method of its own yet, so the chart added the admin API token `bootstrap`. Configure config.server.auth.oidc (or your own tokens) and it goes away.
{{- end }}
{{- end }}
