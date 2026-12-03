#!/usr/bin/env bash
# Deletes the kind cluster up.sh created. Running it when there is no cluster
# is not an error.
#
#   down.sh           delete the cluster
#   down.sh --image   also remove the node image up.sh built
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=versions.env
source "${here}/versions.env"

die() { printf 'down.sh: %s\n' "$*" >&2; exit 1; }

remove_image=0
for arg in "$@"; do
  case "${arg}" in
    --image) remove_image=1 ;;
    *) die "unknown argument ${arg} (usage: down.sh [--image])" ;;
  esac
done

for tool in docker kind; do
  command -v "${tool}" >/dev/null 2>&1 || die "${tool} is not installed"
done

kubeconfig="${KOJO_KIND_KUBECONFIG:-${here}/.kubeconfig}"

if kind get clusters 2>/dev/null | grep -qx "${KIND_CLUSTER_NAME}"; then
  # --kubeconfig keeps kind away from ~/.kube/config, as in up.sh.
  kind delete cluster --name "${KIND_CLUSTER_NAME}" --kubeconfig "${kubeconfig}"
  rm -f "${kubeconfig}"
else
  printf 'down.sh: no kind cluster named %s\n' "${KIND_CLUSTER_NAME}" >&2
fi

if [[ "${remove_image}" == "1" ]] && docker image inspect "${KOJO_KIND_NODE_IMAGE}" >/dev/null 2>&1; then
  docker image rm "${KOJO_KIND_NODE_IMAGE}"
fi
