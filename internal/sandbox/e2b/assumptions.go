package e2b

import (
	"strconv"
	"strings"
)

// This file holds everything the driver relies on that the service's
// documentation (e2b.dev/docs) and its two API specifications (spec/openapi.yml
// and spec/envd of e2b-dev/E2B) do not state outright. Most of it was read in
// the source of the service (e2b-dev/infra) and of its SDKs, and in
// CubeSandbox's documentation, in December 2026; none of it has run against
// a real service. When a service changes, look here first.
//
//  1. GET /sandboxes/{id} reports, in `network` and `allowInternetAccess`,
//     the egress rules the sandbox runs with, and a service that does not
//     apply the rules a create asked for does not report them. This is what
//     Health.EgressEnforced rests on (lockedDown). The create call itself
//     proves nothing: a JSON API ignores fields it does not know.
//  2. A get or a kill with an ID the service finds malformed answers 400,
//     with an unknown one 404. Both mean there is no such sandbox (lookup).
//  3. Metadata is stored and returned unchanged by a get and a listing, and
//     the listing's `metadata` filter matches whole pairs. The driver keeps
//     keys and its own values to letters and digits (driver.go); the session
//     ID, the skill name and the workspace path are passed as they are.
//  4. An entry of `allowOut` that is an IPv4 address opens that address on
//     every port and protocol, and with `denyOut` 0.0.0.0/0 and no domain in
//     `allowOut` nothing else is open, DNS included. The documentation says
//     so for TCP and for "allow wins over deny"; that no name server is
//     opened without a domain entry is in the SDK's description of
//     dnsServers. A sandbox therefore reaches the proxy by address, and the
//     proxy's other ports on that address are reachable as well.
//  5. E2B drops traffic to private, loopback and link-local ranges before
//     the allow list is looked at (DeniedSandboxCIDRs in e2b-dev/infra), so
//     on E2B the proxy needs a public address. CubeSandbox's documentation
//     says it does not add those ranges when internet access is off.
//  6. envd from 0.4.0 runs a process as the template's default user when a
//     call names none; an older envd must be told, and its user is "user"
//     (ENVD_DEFAULT_USER and defaultUsername in the SDKs).
//  7. A process call with basic authentication for "root", and a file upload
//     with username=root, act as root, and root in a sandbox may write under
//     /etc, change a directory's owner, read /proc/<pid>/environ of every
//     process and signal it (installCAScript, prepareScript, killScript).
//  8. envd keeps a process running when the stream that started it ends,
//     its SendSignal reaches that one process and not its children, and a
//     child inherits the variables of the start request, the marker among
//     them (kill). The first two are comments in envd's source.
//  9. envd applies a sandbox's `envVars` to every process and lets the
//     request's `envs` win over them, and it runs the command through
//     /bin/sh, so a command that does not exist ends with the shell's exit
//     code 127 and not with an error of the call.
// 10. The end event of a process reports a signal's death with `exited`
//     false and a status text that names the signal ("signal: killed"), as
//     Go's os.ProcessState prints it (exitCodeOf).
// 11. `allowPublicTraffic: false` makes the sandbox's public URLs ask for
//     the traffic access token but leaves envd's port to the envd access
//     token alone (ingress.go in e2b-dev/infra). The driver sends no traffic
//     access token.
// 12. With `autoPause: false` the service kills a sandbox at its timeout and
//     keeps nothing of it. A sandbox the driver finds paused is not one it
//     can use (lookup).
// 13. A sandbox proxy accepts a file upload whose length is not known in
//     advance (chunked transfer encoding), which is how a stream is sent.
// 14. Every sandbox is a microVM (Health.Isolation). E2B's documentation
//     calls a sandbox "an isolated Linux VM" and CubeSandbox's a
//     hardware-isolated microVM; the API has nothing that says which.
//
// Not established, and so not claimed: that a sandbox can run a Docker
// daemon. Create refuses a spec with NeedsDocker.

// envdDefaultUser is the first envd version with a default user of its own
// (assumption 6).
const envdDefaultUser = "0.4.0"

// legacyUser is the user an older envd is told to use.
const legacyUser = "user"

// rootUser is the user the driver's own setup runs as (assumption 7).
const rootUser = "root"

// versionLess reports whether dotted version a is older than b. A version
// that does not parse is not older than anything: an unknown envd is taken
// to be a current one.
func versionLess(a, b string) bool {
	pa, ok := versionParts(a)
	if !ok {
		return false
	}
	pb, _ := versionParts(b)
	for i := range 3 {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

func versionParts(v string) (parts [3]int, ok bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	fields := strings.Split(v, ".")
	if v == "" || len(fields) > 3 {
		return parts, false
	}
	for i, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil || n < 0 {
			return parts, false
		}
		parts[i] = n
	}
	return parts, true
}

// exitCodeOf turns the end event of a process into an exit code, 128 plus
// the signal's number when a signal ended it, as a shell reports it
// (assumption 10).
func exitCodeOf(end *processEnd) int {
	switch {
	case end == nil:
		return -1
	case end.Exited, end.ExitCode > 0:
		return int(end.ExitCode)
	case strings.Contains(end.Status, "terminated"):
		return 128 + 15
	case strings.Contains(end.Status, "interrupt"):
		return 128 + 2
	case end.ExitCode == 0 && !strings.Contains(end.Status, "signal"):
		// An envd that does not set `exited` for a clean exit.
		return 0
	default:
		return 128 + 9
	}
}
