#!/usr/bin/env bash
# Brings up the kind cluster `make dev-kind` works on (design §11.2):
#
#   node image with gVisor -> kind cluster without a CNI -> Cilium ->
#   Agent Sandbox (pinned release manifest) -> RuntimeClasses -> gVisor check
#
# Every version comes from versions.env. The script can be run again at any
# point: each step checks for, or converges on, its result. It does not install
# kojo; the Makefile does that with the Helm chart afterwards.
#
# The cluster gets its own kubeconfig, test/kind/.kubeconfig, and the script
# passes it to every command. Your ~/.kube/config and its current context are
# not touched, so nothing here can land on another cluster.
#
# Environment:
#   KOJO_KIND_KUBECONFIG     where to write the kubeconfig (default: .kubeconfig
#                            next to this script)
#   KOJO_KIND_SKIP_SMOKE=1   skip the gVisor check at the end
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=versions.env
source "${here}/versions.env"

log() { printf '\n==> %s\n' "$*" >&2; }
die() { printf 'up.sh: %s\n' "$*" >&2; exit 1; }

for tool in docker kind kubectl helm; do
  command -v "${tool}" >/dev/null 2>&1 || die "${tool} is not installed"
done
docker info >/dev/null 2>&1 || die "the Docker daemon is not reachable"

kubeconfig="${KOJO_KIND_KUBECONFIG:-${here}/.kubeconfig}"
context="kind-${KIND_CLUSTER_NAME}"
k() { kubectl --kubeconfig "${kubeconfig}" --context "${context}" "$@"; }

log "Building the node image ${KOJO_KIND_NODE_IMAGE} (kind node + gVisor ${GVISOR_RELEASE})"
docker build \
  --build-arg "KIND_NODE_IMAGE=${KIND_NODE_IMAGE}" \
  --build-arg "GVISOR_RELEASE=${GVISOR_RELEASE}" \
  --build-arg "GVISOR_SHA512_AARCH64=${GVISOR_SHA512_AARCH64}" \
  --build-arg "GVISOR_SHA512_X86_64=${GVISOR_SHA512_X86_64}" \
  --tag "${KOJO_KIND_NODE_IMAGE}" \
  "${here}/node"

if kind get clusters 2>/dev/null | grep -qx "${KIND_CLUSTER_NAME}"; then
  log "kind cluster ${KIND_CLUSTER_NAME} already exists"
  kind export kubeconfig --name "${KIND_CLUSTER_NAME}" --kubeconfig "${kubeconfig}" >/dev/null
else
  log "Creating kind cluster ${KIND_CLUSTER_NAME}"
  # No --wait: the node cannot become Ready before Cilium is installed.
  kind create cluster \
    --name "${KIND_CLUSTER_NAME}" \
    --image "${KOJO_KIND_NODE_IMAGE}" \
    --config "${here}/kind-config.yaml" \
    --kubeconfig "${kubeconfig}"
fi

log "Installing Cilium ${CILIUM_VERSION}"
helm upgrade --install cilium cilium \
  --kubeconfig "${kubeconfig}" \
  --kube-context "${context}" \
  --repo https://helm.cilium.io \
  --version "${CILIUM_VERSION}" \
  --namespace kube-system \
  --values "${here}/cilium-values.yaml" \
  --wait --timeout 10m
k -n kube-system rollout status daemonset/cilium --timeout=10m
k wait --for=condition=Ready nodes --all --timeout=5m

log "Installing Agent Sandbox ${AGENT_SANDBOX_VERSION}"
# Server-side apply: the CRDs are too large for the last-applied annotation.
k apply --server-side --force-conflicts -f "${AGENT_SANDBOX_MANIFEST_URL}"
for crd in sandboxes.agents.x-k8s.io \
           sandboxclaims.extensions.agents.x-k8s.io \
           sandboxtemplates.extensions.agents.x-k8s.io \
           sandboxwarmpools.extensions.agents.x-k8s.io; do
  k wait --for=condition=Established "crd/${crd}" --timeout=2m
done
k -n "${AGENT_SANDBOX_NAMESPACE}" rollout status deployment/agent-sandbox-controller --timeout=5m

log "Applying the RuntimeClasses (gvisor, runc)"
k apply -f "${here}/manifests/runtimeclasses.yaml"

if [[ "${KOJO_KIND_SKIP_SMOKE:-}" == "1" ]]; then
  log "Skipping the gVisor check (KOJO_KIND_SKIP_SMOKE=1)"
else
  log "Checking that a pod starts under gVisor"
  k delete -f "${here}/manifests/gvisor-smoke.yaml" --ignore-not-found --wait=true >/dev/null
  k apply -f "${here}/manifests/gvisor-smoke.yaml" >/dev/null
  if ! k -n default wait --for=jsonpath='{.status.phase}'=Succeeded pod/kojo-gvisor-smoke --timeout=3m; then
    k -n default describe pod/kojo-gvisor-smoke >&2 || true
    k -n default logs pod/kojo-gvisor-smoke >&2 || true
    die "the gVisor pod did not succeed; the runsc handler does not work on this host"
  fi
  k -n default logs pod/kojo-gvisor-smoke >&2
  k delete -f "${here}/manifests/gvisor-smoke.yaml" --wait=false >/dev/null
fi

log "kind cluster ${KIND_CLUSTER_NAME} is ready"
printf 'export KUBECONFIG=%s\n' "${kubeconfig}"
