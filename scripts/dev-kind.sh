#!/usr/bin/env bash
# The local stack of `make dev-kind`: kōjō on a kind cluster, installed with
# the Helm chart of the working tree. No cloud account, no API key.
#
#   scripts/dev-kind.sh          bring the stack up (run it again after a change)
#   scripts/dev-kind.sh --down   delete the cluster
#
# What it does:
#   1. test/kind/up.sh: the kind cluster with Cilium (the CNI, so the sandbox
#      egress policies are enforced for real), a node image with gVisor, and
#      the Agent Sandbox release pinned in test/kind/versions.env;
#   2. builds ghcr.io/xavidop/kojo:dev (scripts/docker-build.sh), adds
#      testdata/recordings to it as ghcr.io/xavidop/kojo:dev-kind, builds the
#      Slack mock of test/slackmock, the Sentry mock of test/sentrymock and
#      the sandbox toolchain image (deploy/toolchain), and loads them into
#      the cluster;
#   3. runs a throwaway Forgejo, the Slack mock and the Sentry mock in the
#      namespace kojo, and seeds Forgejo (scripts/dev-seed-forgejo.sh);
#   4. installs charts/kojo with charts/kojo/ci/render/dev-kind-values.yaml:
#      the k8s driver on gVisor, kojo-proxy, the bundled Postgres, the
#      NetworkPolicy and CiliumNetworkPolicy lock-down, mock models, and
#      sandboxes capped at 1 CPU and 2Gi (sandbox.max_resources), so that
#      the built-in kits fit the one node of a 4-CPU CI runner;
#   5. enables the demo repository in kōjō, and writes .kojo/e2e.env, which
#      is what `make e2e` reads (it forwards the services to local ports
#      while the tests run).
#
# The cluster has its own kubeconfig, test/kind/.kubeconfig (override with
# KOJO_KIND_KUBECONFIG); your ~/.kube/config is not touched.
# KOJO_LIVE_MODELS=1 calls the real model providers instead of the recordings,
# with the provider API keys of your environment.
#
# Needs docker (running), kind, kubectl, helm, go, curl and jq.
set -euo pipefail
cd "$(dirname "$0")/.."
root="$PWD"

die() { echo "dev-kind: $*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "$1 is not installed: $2"; }
usage() { sed -n '2,/^set -euo/{/^set -euo/d;s/^# \{0,1\}//;p;}' "$0"; }

[ -f test/kind/versions.env ] || die "test/kind/versions.env is missing"
# shellcheck source-path=SCRIPTDIR source=../test/kind/versions.env
. test/kind/versions.env

case "${1:-}" in
	"") ;;
	--down)
		[ -f test/kind/down.sh ] || die "test/kind/down.sh is missing"
		exec bash test/kind/down.sh
		;;
	-h | --help) usage; exit 0 ;;
	*) usage >&2; die "unknown argument: $1" ;;
esac
[ $# -le 1 ] || die "expected at most one argument"

need docker "https://docs.docker.com/get-docker/"
need kind "https://kind.sigs.k8s.io/docs/user/quick-start/#installation"
need kubectl "https://kubernetes.io/docs/tasks/tools/"
need helm "https://helm.sh/docs/intro/install/"
need go "https://go.dev/dl/"
need jq "https://jqlang.org/download/"
need curl "https://curl.se/"
docker info >/dev/null 2>&1 || die "the Docker daemon is not running"
[ -f test/kind/up.sh ] || die "test/kind/up.sh is missing"

kubeconfig="${KOJO_KIND_KUBECONFIG:-$root/test/kind/.kubeconfig}"
context="kind-$KIND_CLUSTER_NAME"
ns=kojo
k() { kubectl --kubeconfig "$kubeconfig" --context "$context" "$@"; }

set -a
# The fixed development values the compose stack uses too.
# shellcheck source-path=SCRIPTDIR source=../deploy/compose/dev.env
. deploy/compose/dev.env
set +a

echo "==> test/kind/up.sh"
bash test/kind/up.sh

echo "==> build the images"
arch="${ARCH:-$(docker version --format '{{.Server.Arch}}')}"
bash scripts/docker-build.sh ghcr.io/xavidop/kojo:dev
# The recorded model responses, at /recordings in the image: a ConfigMap is
# too small for them and flat, and a kind node has no view of the repository.
ctx="$(mktemp -d)"
trap 'rm -rf "$ctx"' EXIT
mkdir -p "$ctx/recordings" "$ctx/slackmock" "$ctx/sentrymock"
if [ -d testdata/recordings ]; then cp -R testdata/recordings/. "$ctx/recordings/"; fi
docker build -q -t ghcr.io/xavidop/kojo:dev-kind -f - "$ctx" >/dev/null <<'DOCKERFILE'
FROM ghcr.io/xavidop/kojo:dev
COPY recordings /recordings
DOCKERFILE
CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -o "$ctx/slackmock/slackmock" ./test/slackmock/cmd/slackmock
docker build -q -t kojo-slackmock:dev -f - "$ctx/slackmock" >/dev/null <<'DOCKERFILE'
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY slackmock /usr/local/bin/slackmock
USER 65532:65532
ENTRYPOINT ["slackmock"]
DOCKERFILE
CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -o "$ctx/sentrymock/sentrymock" ./test/sentrymock/cmd/sentrymock
docker build -q -t kojo-sentrymock:dev -f - "$ctx/sentrymock" >/dev/null <<'DOCKERFILE'
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY sentrymock /usr/local/bin/sentrymock
USER 65532:65532
ENTRYPOINT ["sentrymock"]
DOCKERFILE

# What a sandbox runs when a skill's kit names no image.
bash scripts/toolchain-build.sh ghcr.io/xavidop/kojo-toolchain:dev

echo "==> load the images into kind cluster $KIND_CLUSTER_NAME"
kind load docker-image ghcr.io/xavidop/kojo:dev-kind kojo-slackmock:dev kojo-sentrymock:dev ghcr.io/xavidop/kojo-toolchain:dev --name "$KIND_CLUSTER_NAME"

echo "==> Forgejo, the Slack mock and the Sentry mock (namespace $ns)"
k create namespace "$ns" --dry-run=client -o yaml | k apply -f - >/dev/null
k -n "$ns" apply -f - >/dev/null <<YAML
apiVersion: apps/v1
kind: Deployment
metadata:
  name: forgejo
  labels: {app.kubernetes.io/name: forgejo, app.kubernetes.io/part-of: kojo-dev}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector:
    matchLabels: {app.kubernetes.io/name: forgejo}
  template:
    metadata:
      labels: {app.kubernetes.io/name: forgejo, app.kubernetes.io/part-of: kojo-dev}
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      securityContext: {runAsNonRoot: true, runAsUser: 1000, runAsGroup: 1000, fsGroup: 1000}
      containers:
        - name: forgejo
          # The image of deploy/compose/docker-compose.dev.yml.
          image: codeberg.org/forgejo/forgejo:17.0.2-rootless@sha256:39362ab93a94c0c9b8b330d2a877ddbb3f02fa8c0cba1b8d686d437b39f36a04
          env:
            - {name: FORGEJO__security__INSTALL_LOCK, value: "true"}
            - {name: FORGEJO__database__DB_TYPE, value: sqlite3}
            - {name: FORGEJO__server__ROOT_URL, value: "http://forgejo.$ns.svc:3000/"}
            - {name: FORGEJO__server__DISABLE_SSH, value: "true"}
            - {name: FORGEJO__service__DISABLE_REGISTRATION, value: "true"}
            - {name: FORGEJO__webhook__ALLOWED_HOST_LIST, value: "*"}
            - {name: FORGEJO__actions__ENABLED, value: "false"}
            - {name: FORGEJO__log__LEVEL, value: Warn}
          ports:
            - {name: http, containerPort: 3000}
          readinessProbe:
            httpGet: {path: /api/healthz, port: http}
            periodSeconds: 3
          volumeMounts:
            - {name: data, mountPath: /var/lib/gitea}
            - {name: tmp, mountPath: /tmp}
      volumes:
        # Throwaway: the forge starts empty with every new pod.
        - {name: data, emptyDir: {}}
        - {name: tmp, emptyDir: {}}
---
apiVersion: v1
kind: Service
metadata:
  name: forgejo
  labels: {app.kubernetes.io/name: forgejo, app.kubernetes.io/part-of: kojo-dev}
spec:
  selector: {app.kubernetes.io/name: forgejo}
  ports:
    - {name: http, port: 3000, targetPort: http}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: slackmock
  labels: {app.kubernetes.io/name: slackmock, app.kubernetes.io/part-of: kojo-dev}
spec:
  replicas: 1
  selector:
    matchLabels: {app.kubernetes.io/name: slackmock}
  template:
    metadata:
      labels: {app.kubernetes.io/name: slackmock, app.kubernetes.io/part-of: kojo-dev}
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      securityContext: {runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532}
      containers:
        - name: slackmock
          image: kojo-slackmock:dev
          imagePullPolicy: Never
          args:
            - -listen=:8090
            - -kojo-url=http://kojo.$ns.svc:8080
            - -signing-secret=$SLACK_SIGNING_SECRET
            - -bot-token=$SLACK_BOT_TOKEN
          ports:
            - {name: http, containerPort: 8090}
          readinessProbe:
            httpGet: {path: /healthz, port: http}
            periodSeconds: 3
          securityContext:
            readOnlyRootFilesystem: true
            allowPrivilegeEscalation: false
            capabilities: {drop: [ALL]}
---
apiVersion: v1
kind: Service
metadata:
  name: slackmock
  labels: {app.kubernetes.io/name: slackmock, app.kubernetes.io/part-of: kojo-dev}
spec:
  selector: {app.kubernetes.io/name: slackmock}
  ports:
    - {name: http, port: 8090, targetPort: http}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: sentrymock
  labels: {app.kubernetes.io/name: sentrymock, app.kubernetes.io/part-of: kojo-dev}
spec:
  replicas: 1
  selector:
    matchLabels: {app.kubernetes.io/name: sentrymock}
  template:
    metadata:
      labels: {app.kubernetes.io/name: sentrymock, app.kubernetes.io/part-of: kojo-dev}
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      securityContext: {runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532}
      containers:
        - name: sentrymock
          image: kojo-sentrymock:dev
          imagePullPolicy: Never
          args:
            - -listen=:8092
            - -org=test-org
            - -token=$SENTRY_TOKEN
          ports:
            - {name: http, containerPort: 8092}
          readinessProbe:
            httpGet: {path: /healthz, port: http}
            periodSeconds: 3
          securityContext:
            readOnlyRootFilesystem: true
            allowPrivilegeEscalation: false
            capabilities: {drop: [ALL]}
---
apiVersion: v1
kind: Service
metadata:
  name: sentrymock
  labels: {app.kubernetes.io/name: sentrymock, app.kubernetes.io/part-of: kojo-dev}
spec:
  selector: {app.kubernetes.io/name: sentrymock}
  ports:
    - {name: http, port: 8092, targetPort: http}
YAML
# The mock images' tags do not change between builds: restart to pick up new ones.
k -n "$ns" rollout restart deployment/slackmock deployment/sentrymock >/dev/null
k -n "$ns" rollout status deployment/forgejo --timeout 5m
k -n "$ns" rollout status deployment/slackmock --timeout 5m
k -n "$ns" rollout status deployment/sentrymock --timeout 5m

echo "==> seed Forgejo"
tokens="$(FORGEJO_EXEC="kubectl --kubeconfig $kubeconfig --context $context -n $ns exec deploy/forgejo --" \
	bash scripts/dev-seed-forgejo.sh "http://kojo.$ns.svc:8080/webhooks/forgejo")"
token="$(sed -n 's/^FORGEJO_TOKEN=//p' <<<"$tokens")"
maintainer_token="$(sed -n 's/^FORGEJO_MAINTAINER_TOKEN=//p' <<<"$tokens")"
[ -n "$token" ] && [ -n "$maintainer_token" ] || die "the seed script printed no tokens"

# The client secret that signs the Sentry mock's alerts, made for this
# install as the compose stack makes its own: test-only, never a real one.
sentry_secret="$(od -An -tx1 -N32 /dev/urandom | tr -d ' \n')"
[ ${#sentry_secret} -eq 64 ] || die "could not generate the Sentry client secret"

echo "==> helm upgrade --install kojo charts/kojo"
args=(--set-string "secrets.create.FORGEJO_TOKEN=$token" --set-string "secrets.create.SENTRY_CLIENT_SECRET=$sentry_secret")
if [ "${KOJO_LIVE_MODELS:-}" = 1 ]; then
	args+=(--set-string "extraEnv[0].name=KOJO_LIVE_MODELS" --set-string "extraEnv[0].value=1")
	for key in ANTHROPIC_API_KEY OPENAI_API_KEY GEMINI_API_KEY OPENROUTER_API_KEY; do
		if [ -n "${!key:-}" ]; then args+=(--set-string "secrets.create.$key=${!key}"); fi
	done
fi
# kōjō is forwarded to this port (and e2e reaches it there), so the links it
# writes into pull requests name it.
port="${KOJO_DEV_PORT:-8080}"
args+=(--set-string "config.server.public_url=http://localhost:$port")
helm upgrade --install kojo charts/kojo \
	--kubeconfig "$kubeconfig" --kube-context "$context" \
	--namespace "$ns" \
	--values charts/kojo/ci/render/dev-kind-values.yaml \
	"${args[@]}" \
	--wait --timeout 10m
# The image tag does not change between builds either.
k -n "$ns" rollout restart deployment/kojo deployment/kojo-proxy >/dev/null
k -n "$ns" rollout status deployment/kojo --timeout 5m
k -n "$ns" rollout status deployment/kojo-proxy --timeout 5m

repo="forgejo/$FORGEJO_ADMIN_USER/demo"
echo "==> enable $repo in kōjō"
# A runtime setting, set through the API as the dashboard does. The API is
# reached through a port-forward that lives for this one call. It is kubectl
# itself, not the k function: in the background a function runs in a subshell,
# $! is that subshell, and killing it left kubectl holding the port.
kubectl --kubeconfig "$kubeconfig" --context "$context" -n "$ns" port-forward svc/kojo "$port:8080" >/dev/null 2>&1 &
forward=$!
trap 'kill "$forward" 2>/dev/null || true; rm -rf "$ctx"' EXIT
ready=""
for _ in $(seq 1 60); do
	if curl -fsS -o /dev/null "http://localhost:$port/readyz" 2>/dev/null; then ready=1; break; fi
	sleep 1
done
[ -n "$ready" ] || die "kōjō did not answer on the port-forward to svc/kojo"
curl -fsS -o /dev/null -X PUT "http://localhost:$port/api/v1/config/object?scope=org&object=repos" \
	-H "Authorization: Bearer $KOJO_ADMIN_TOKEN" -H "Content-Type: application/json" \
	--data-binary "$(jq -nc --arg repo "$repo" '{content: {repos: {($repo): {enabled: true}}}, message: "enable the demo repository of the dev stack"}')" ||
	die "could not enable $repo in kōjō"
# One developer uses this stack under three names: the dashboard's local admin
# (dev@localhost), the API token `dev` of the CLI, and the Forgejo account
# that writes the mentions. Linked, what a session remembers for one of them
# is under "Mine" in the dashboard's Memory page.
curl -fsS -o /dev/null -X PUT "http://localhost:$port/api/v1/config/object?scope=org&object=settings/memory" \
	-H "Authorization: Bearer $KOJO_ADMIN_TOKEN" -H "Content-Type: application/json" \
	--data-binary "$(jq -nc --arg user "$FORGEJO_ADMIN_USER" '{content: {identities: [{email: "dev@localhost", logins: ["token:dev", ("forgejo:" + $user)]}]}, message: "one developer: link the accounts of the dev stack"}')" ||
	die "could not link the dev accounts in kōjō"
kill "$forward" 2>/dev/null || true

# Where the stack is, for make e2e. The services are inside the cluster:
# scripts/e2e.sh forwards them to these local ports while the tests run.
mkdir -p .kojo
cat >.kojo/e2e.env <<EOF
# Written by scripts/dev-kind.sh: the running dev stack, for make e2e.
KOJO_E2E_KUBECONFIG=$kubeconfig
KOJO_E2E_NAMESPACE=$ns
KOJO_E2E_URL=http://localhost:$port
KOJO_E2E_TOKEN=$KOJO_ADMIN_TOKEN
KOJO_E2E_REPO=$repo
KOJO_E2E_FORGEJO_URL=http://localhost:${KOJO_DEV_FORGEJO_PORT:-3000}
KOJO_E2E_FORGEJO_TOKEN=$maintainer_token
KOJO_E2E_BOT=$FORGEJO_BOT_USER
KOJO_E2E_SLACKMOCK_URL=http://localhost:${KOJO_DEV_SLACKMOCK_PORT:-8090}
KOJO_E2E_SENTRY_SECRET=$sentry_secret
EOF

cat <<EOF

kōjō runs in namespace $ns of kind cluster $KIND_CLUSTER_NAME.

  export KUBECONFIG=$kubeconfig
  kubectl -n $ns port-forward svc/kojo $port:8080          # dashboard and API (token: $KOJO_ADMIN_TOKEN)
  kubectl -n $ns port-forward svc/forgejo 3000:3000       # Forgejo ($FORGEJO_ADMIN_USER / $FORGEJO_ADMIN_PASSWORD), repository $FORGEJO_ADMIN_USER/demo
  kubectl -n $ns port-forward svc/slackmock 8090:8090     # Slack mock (POST /mock/mention, GET /mock/messages)
  kubectl -n $ns port-forward svc/sentrymock 8092:8092   # Sentry mock (the issue API kōjō reads)
  kubectl -n $ns exec deploy/kojo -- kojo doctor -f /etc/kojo/kojo.yaml

Comment "@$FORGEJO_BOT_USER fix this" on the issue of the demo repository to start a session.
End-to-end scenarios against this cluster: make e2e
Driver conformance on this cluster: make conformance DRIVER=k8s
Stop: make dev-down
EOF
