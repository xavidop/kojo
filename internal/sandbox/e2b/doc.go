// Package e2b is the sandbox driver for E2B-compatible services: E2B Cloud,
// a self-hosted E2B, and CubeSandbox, which serves the same API. Each
// sandbox is a microVM the service runs; kōjō reaches it over the network.
//
// Two APIs are used (api.go has every path and header):
//
//   - the control API, with the team's API key: create a sandbox from a
//     template, get, list and kill sandboxes, replace a sandbox's egress
//     rules;
//   - envd, the daemon in each sandbox, with the access token the control
//     API hands out for that sandbox: start a process and follow its output,
//     signal it, upload a file.
//
// How the contract maps onto them:
//
//   - A spec's image is a template name or ID (Options.Template when the
//     spec has none). CPU, memory and disk are the template's: the spec's
//     resources are not sent. The workspace is a directory in the sandbox's
//     own filesystem and lives as long as the sandbox.
//   - The session, the skill, the expiry and the sandbox's proxy token are
//     stored as sandbox metadata, and the spec's environment as the
//     sandbox's environment variables. All state is at the service, so
//     another process finds a sandbox again with Get; only the credential
//     placeholders are kept in memory and return with the next ApplyPolicy.
//   - The spec's TTL is the service's timeout, after which the service kills
//     the sandbox. Reap removes what is past its TTL as well, going by the
//     metadata, and clears the proxy's policies.
//   - Exec starts a process through envd and follows its event stream. A
//     command's standard input is uploaded to a file first and opened by a
//     one-line shell wrapper. A timeout kills every process that carries the
//     Exec's marker in its environment, as the other drivers do.
//   - CopyIn and CopyOut stream tar through such a process.
//
// Egress and credentials work as with the docker and k8s drivers: a sandbox
// reaches the network only through kojo-proxy, which holds the allowlist and
// the credentials, and the sandbox gets placeholders, the proxy's address
// with its own ID and token, and the proxy's CA. What stops a sandbox from
// going around the proxy is the service's own firewall: every sandbox is
// created with all outbound traffic denied and one exception, the IPv4
// address of the proxy. The driver reads the sandbox back and only counts
// the restriction as in place when the service reports it; Create refuses a
// sandbox without it unless Options.AllowOpenEgress is set, and Health says
// which of the two holds. The sandbox's public URLs are closed to anyone
// without its traffic access token as well, so that a process in the sandbox
// cannot serve data to the outside.
//
// The proxy must therefore be at an address the service's sandboxes can
// connect to, which for a hosted service is a public one, and the sandbox is
// told that address as a number: with everything else denied it cannot look
// a name up. For the same reason the driver empties the resolver
// configuration of a sandbox it found restricted, so that a lookup fails at
// once. The connection from a sandbox to the proxy is plain HTTP proxy
// protocol, as with the other drivers; what travels in it is TLS wherever
// the destination is.
//
// Health needs a sandbox to tell whether the service restricts egress. When
// this process has created none and none is running, it creates one from
// Options.Template for a moment.
//
// A template must provide /bin/sh, id, mkdir, chown, cat, mv, rm, tar, tr,
// grep and kill (BusyBox or coreutils), CA certificates, and whatever the
// skills run: git above all.
//
// assumptions.go lists what the driver takes for granted beyond the
// service's documentation.
package e2b
