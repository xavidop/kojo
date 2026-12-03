# test/kind

The kind cluster the Kubernetes sandbox driver is developed and tested on (design §11.2). `make dev-kind` calls `up.sh` and then installs kōjō with the Helm chart; `make dev-down` calls `down.sh`.

## What `up.sh` builds

1. A node image: the pinned kind node plus gVisor (`runsc`, `containerd-shim-runsc-v1` and the `gvisor-bin/` helpers) and a containerd runtime handler named `runsc`. See `node/`.
2. A one-node kind cluster without the default CNI (`kind-config.yaml`).
3. Cilium as the CNI (`cilium-values.yaml`), so NetworkPolicy and FQDN egress policies are enforced for real.
4. Agent Sandbox from its pinned release manifest: the CRDs and the controller, started with `--extensions`.
5. Two RuntimeClasses (`manifests/runtimeclasses.yaml`): `gvisor`, and `runc` labelled `kojo.dev/insecure-dev=true`, which the driver only accepts in dev mode.
6. A check that a pod really starts under gVisor (`manifests/gvisor-smoke.yaml`). Skip it with `KOJO_KIND_SKIP_SMOKE=1`.

Every step converges, so `up.sh` can be run again on a cluster that exists.

Kata is not here. kind nodes are containers and Kata needs to start VMs; it is covered by a scheduled CI job on nodes with nested virtualization.

## Sandbox sizes

The cluster is one node with the CPUs and memory of the Docker host: 4 CPUs on a GitHub-hosted CI runner. The built-in kits ask for up to 8 CPUs and 16Gi, and the node also runs the control plane, Cilium, Agent Sandbox and, after `make dev-kind`, kōjō with everything around it. A sandbox pod that asks for more than the node has left stays unschedulable, so the dev stack caps every sandbox at 1 CPU and 2Gi with `sandbox.max_resources` (`charts/kojo/ci/render/dev-kind-values.yaml`). The driver's own integration tests ask for 200m and 128Mi. A sandbox whose pod does not fit anyway fails to start after `sandbox.k8s.unschedulable_timeout` (2 minutes), with the scheduler's reason.

## Versions

`versions.env` pins the kind node image, Cilium, Agent Sandbox and gVisor. The Helm chart, the Makefile and CI read the same file. Change one value at a time, then run `./up.sh` and `make conformance DRIVER=k8s`.

## Your kubeconfig is not touched

The cluster's kubeconfig is written to `test/kind/.kubeconfig` (ignored by git), and both scripts pass it to every command. `~/.kube/config` and its current context stay as they are.

```bash
./up.sh
export KUBECONFIG=$PWD/.kubeconfig   # up.sh prints this line
kubectl get runtimeclass
./down.sh                            # --image also removes the node image
```

`KOJO_KIND_KUBECONFIG` moves the file.

## Tests that use the cluster

```bash
# The shared driver suite, with kojo-proxy running in the test process.
make conformance DRIVER=k8s

# The driver's own integration tests (claim, exec, copy, timeout, warm pool, TTL).
KOJO_K8S_KUBECONFIG=$PWD/.kubeconfig go test -tags integration ./internal/sandbox/k8s/
```

Both default to the `gvisor` RuntimeClass; `KOJO_K8S_RUNTIME_CLASS=runc` runs them on plain containers.

## Requirements

Docker, kind (the release in `versions.env`), kubectl and helm. gVisor needs a Linux 5.6 or newer kernel in the Docker VM or host, on amd64 or arm64.
