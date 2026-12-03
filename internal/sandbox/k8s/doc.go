// Package k8s is the sandbox driver for Kubernetes Agent Sandbox
// (kubernetes-sigs/agent-sandbox): one claim per session, isolated by the
// cluster's Kata or gVisor RuntimeClass.
//
// It was written against Agent Sandbox v1.0.12, whose API is
// agents.x-k8s.io/v1beta1 (Sandbox) and extensions.agents.x-k8s.io/v1beta1
// (SandboxTemplate, SandboxWarmPool, SandboxClaim). The custom resources are
// handled as unstructured objects through the dynamic client, and every
// object the driver writes is built in resources.go, so a change in the
// upstream schema is a one-file edit.
//
// # Mapping
//
//   - SandboxTemplate "kojo-<skill>": image, resources, RuntimeClass, the
//     workspace volume claim and the CA trust of the egress proxy. Create
//     calls EnsureTemplate, which writes it again when the skill's kit
//     changed. The kit's CPU and memory are the container's requests and
//     limits and its disk the volume's size, each lowered to
//     Options.MaxResources when it asks for more.
//   - SandboxWarmPool "kojo-<skill>": always there, because a claim binds to
//     a template through its warm pool in this API version. WarmPoolSize is
//     its replica count; zero keeps no pod warm.
//   - SandboxClaim "kojo-<random>": one per sandbox. Its name is the sandbox
//     ID. It carries the labels kojo.dev/session and kojo.dev/skill and the
//     annotation kojo.dev/expires-at. Reap deletes claims past that time and
//     forgets their proxy policy. The claim also has a shutdownTime ten
//     minutes later, so the Agent Sandbox controller deletes it when kōjō is
//     down.
//   - Sandbox: created by the controller for the claim. Its pod is where Exec
//     runs.
//
// # Guarantees
//
//   - The driver refuses a RuntimeClass that is neither Kata (microVM) nor
//     gVisor, unless it runs in dev mode and the RuntimeClass is labelled
//     kojo.dev/insecure-dev=true. NeedsDocker needs Kata.
//   - No real credential is written to the cluster. The pod spec, the claim
//     and the ConfigMap hold the proxy's CA certificate and placeholders. The
//     resolved credentials go to the proxy only, through proxy.Controller.
//   - Every command runs with HTTP(S)_PROXY pointing at kojo-proxy with the
//     sandbox's own ID and token, a CA bundle of system roots plus the proxy
//     CA, and a KOJO_CRED_<NAME> placeholder per credential. They are set per
//     Exec, not in the pod spec, so a pod from a warm pool works unchanged.
//   - A command that times out is killed in the pod, with every process it
//     started, and reported with exit code 124.
//   - A pod that stays unschedulable (PodScheduled False, reason
//     Unschedulable) for Options.UnschedulableTimeout fails Create with the
//     scheduler's message and the pod's request, and its claim is deleted.
//   - Sandbox pods carry kojo.dev/sandbox=true, the label the Helm chart's
//     network policies select. Their service account token is not mounted.
//
// # Caveats
//
//   - The proxy variables direct traffic; they do not force it. What forces
//     it is a NetworkPolicy or CiliumNetworkPolicy that only lets sandbox
//     pods reach kojo-proxy. The Helm chart ships one; Health reports
//     EgressEnforced false when none selects the sandbox pods. The templates
//     set networkPolicyManagement: Unmanaged, because Agent Sandbox's own
//     default policy blocks private addresses, which is where the proxy is.
//   - The image needs sh, env, tar, tr, grep and kill, and must tolerate an
//     arbitrary command as PID 1 being replaced by a sleep loop.
//   - Exec environment is per command. A daemon the image starts by itself
//     does not get the proxy settings.
//   - The CA bundle's system roots are those of the machine kōjō runs on,
//     not of the sandbox image.
//   - A claim that sets no environment can adopt a warm pod; the workspace
//     volume comes from the template, so warm pods have theirs already.
//   - There is one template per skill, replaced in place when the kit
//     changes. A claim created in the same instant may still get the previous
//     revision, and two kit revisions of one skill used side by side keep
//     replacing each other's template and warm pods.
package k8s
