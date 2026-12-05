package sbx

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// This file holds everything the driver assumes about sbx that Docker's
// documentation (v0.55.0) does not state outright. All of it held against a
// real sbx 0.55.0 on macOS (the conformance suite, TestGeneratedKitsValidate
// and TestRealEgressAndCredentials, tag integration); none of it was run on
// Linux. When sbx changes, look here first.
//
//  1. `sbx version` prints its version as the first dotted number in its
//     output (parseVersion). The output format is not documented.
//  2. `sbx policy check network HOST` exits 0 for an allowed host and exits 1
//     with "Denied" in its output for a denied one (documented), and any other
//     outcome means the daemon could not answer (policyDenied).
//  3. `sbx exec -i` passes stdin and stdout through unchanged when no TTY is
//     requested, so tar streams survive it (copyInScript, CopyOut).
//  4. `sbx secret set SERVICE --sandbox ID` reads the value of a
//     kit-declared service from stdin the way the documented
//     `echo $KEY | sbx secret set anthropic` does. (That sbx accepts a
//     credential@1 entry without apiKey.name, "inject-only" in the kit spec,
//     is confirmed: `sbx kit validate` 0.55.0 passes such a kit, see
//     TestGeneratedKitsValidate.)
//  5. `sbx create` accepts an absolute kit directory (the docs show ./dir),
//     and with --no-input it does not stop to ask about privileged@1 or
//     credential approvals that the bindings file already grants.
//  6. long-running@1 keeps a sandbox created with `sbx create` running, as it
//     does for `sbx run` (the docs describe it for both in one sentence).
//  7. A process started by `sbx exec -e NAME=VALUE` and its children carry
//     NAME in /proc/<pid>/environ and the exec user may signal them
//     (killScript).
//  8. Killing the local `sbx exec` process does not by itself stop the
//     command in the VM, which is why a timeout runs killScript.
//  9. HTTP rules (readOnlyRules), measured on sbx 0.55.0 on macOS on
//     2026-12-04: a sandbox-scoped `policy deny network --method M --path
//     GLOB` applies to a kit host whose credential sbx injects, and a
//     request it blocks gets sbx's own 403 with the body "Blocked by local
//     rule for HOST:443" (TestRealReadOnlyCredential). A deny wins over an
//     allow whatever their paths, so a write cannot be allowed back as an
//     exception. In a path glob "?" is refused, a trailing "/" and dot
//     segments are refused, "**" is zero or more segments, "*" does not
//     cross "/", a negated class such as "[!a]" matches "/" unless it lists
//     it, "!" outside a class and "." are plain characters, and matching
//     ignores case (the help says so for paths). sbx matches a rule against
//     the request's path after decoding percent-escapes and dropping empty
//     and "." segments and a trailing "/": "/post/", "/post//",
//     "//api/x", "/post/./x", "/api//v4/..." and "/%61pi/..." meet the
//     rules for the clean paths. It refuses a path with a ".." segment
//     before any rule, with a 403 whose body says "Denied due to an invalid
//     authorization request", and does not send it (a reviewer's probe,
//     then TestRealReadOnlyCredential, both on sbx 0.55.0, 2026-12-04).
//     A credential whose inject domain is localhost:PORT (a forge on this
//     machine over plain HTTP, reached as host.docker.internal:PORT) was
//     not set on the requests the rules let through, while the rules
//     applied there (sbx 0.55.0, 2026-12-05). The dev stack's
//     repositories are public, so its clones need no credential.
//  10. `policy deny network` prints "Added rule <ID> ..." with the new
//     rule's ID, a UUID (addedRuleID), and `policy rm network --sandbox ID
//     --id RULE_ID` removes that one rule (removing by --resource left HTTP
//     rules in place). `sbx rm` removes a sandbox's HTTP rules with it.
//  11. A kit's network policy names hosts as the allowlist writes them. A
//     host without a port allows every port in sbx; "host:PORT" allows
//     that port (localForge in real_test.go). kojo-proxy reads an entry
//     without a port as 443 and 80 only. The driver does not write such an
//     entry as "host:443" and "host:80", because how sbx combines ports
//     with "*." patterns and with a credential's inject domain is not
//     measured, so on sbx an entry without a port stays wider.

// MinVersion is the oldest sbx release with every kit capability the driver
// uses (privileged@1 arrived in v0.48.0, which also settled the CLI's
// structured output).
const MinVersion = "0.48.0"

// exitCannotRun is what `sbx exec` exits with when it could not run the
// command at all, for example because the sandbox is gone.
const exitCannotRun = 125

// egressProbeHost is a host no policy names. If the global policy allows it,
// the preset is allow-all and the per-sandbox allowlist decides nothing.
const egressProbeHost = "egress-probe.kojo.invalid"

var versionPattern = regexp.MustCompile(`\d+\.\d+\.\d+`)

// parseVersion extracts the version from `sbx version` output.
func parseVersion(out string) string {
	return versionPattern.FindString(out)
}

// versionLess reports whether dotted version a is older than b. Missing or
// non-numeric parts count as zero.
func versionLess(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(as), len(bs)) {
		var x, y int
		if i < len(as) {
			x, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			y, _ = strconv.Atoi(bs[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}

var addedRulePattern = regexp.MustCompile(`(?i)\badded rule ([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\b`)

// addedRuleID reads the ID of the one rule `sbx policy deny network` added
// from what it printed.
func addedRuleID(output string) (string, error) {
	m := addedRulePattern.FindAllStringSubmatch(output, -1)
	if len(m) != 1 {
		return "", fmt.Errorf("could not read one rule ID from sbx's output %q", cliMessage(output))
	}
	return m[0][1], nil
}

// policyDenied interprets `sbx policy check network`: denied is true when the
// daemon said the host is denied, ok is false when it gave no verdict.
func policyDenied(exitCode int, output string) (denied, ok bool) {
	switch {
	case exitCode == 0:
		return false, true
	case exitCode == 1 && strings.Contains(strings.ToLower(output), "denied"):
		return true, true
	default:
		return false, false
	}
}

// notSignedIn reports whether sbx refused a command because nobody is signed
// in to Docker on this host. Confirmed against sbx 0.55.0, which prints
// "error: not signed in to Docker" and then "  try: sbx login" for every
// command that needs the daemon, `ls` and `policy check` included.
func notSignedIn(output string) bool {
	return strings.Contains(strings.ToLower(output), "not signed in")
}

// policyUninitialized reports whether sbx refused a command because the
// host's global network policy was never chosen. Confirmed against sbx
// 0.55.0: after `sbx login`, `policy check`, `policy ls` and `create` all
// print "error: global network policy has not been initialized" and exit 1
// until someone runs `sbx policy init`.
func policyUninitialized(output string) bool {
	return strings.Contains(strings.ToLower(output), "network policy has not been initialized")
}

// cliMessage turns what sbx printed on stderr into one line. sbx puts the
// error on one line and a hint ("try: ...") on the next: both matter, so
// neither is dropped.
func cliMessage(stderr string) string {
	var parts []string
	for _, line := range strings.Split(stderr, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			parts = append(parts, strings.TrimPrefix(line, "error: "))
		}
	}
	msg := strings.Join(parts, "; ")
	if len(msg) > 600 {
		msg = msg[:600] + "…"
	}
	return msg
}

// hostFromSandbox is the name the machine sbx runs on has inside a sandbox.
// Confirmed against sbx 0.55.0: `localhost` in a sandbox is the VM itself,
// host.docker.internal:PORT reaches a service on the host, and sbx's policy
// calls that destination localhost:PORT, so an allow rule for localhost:PORT
// is what lets it through.
const hostFromSandbox = "host.docker.internal"

// loopbackGitEnv makes git reach a forge that runs on the same machine as
// kōjō (the dev stack's Forgejo on localhost). For every allowed loopback
// host it returns git configuration, as environment variables, that rewrites
// URLs on that host to hostFromSandbox. Only git is covered: it is the one
// thing the core runs against the forge from inside a sandbox. first is the
// number of git configuration entries the caller already passes this way:
// the rewrites are numbered after them.
func loopbackGitEnv(allowed []string, first int) map[string]string {
	env := map[string]string{}
	n := first
	for _, h := range allowed {
		name, port, _ := strings.Cut(h, ":")
		if name != "localhost" && name != "127.0.0.1" {
			continue
		}
		// A host without a port stands for every port, so both "host/" and
		// "host:" are rewritten; the separator keeps localhost.example.com
		// out of it.
		seps := []string{"/", ":"}
		target := hostFromSandbox
		if port != "" {
			seps, target = []string{"/"}, target+":"+port
		}
		for _, scheme := range []string{"http", "https"} {
			for _, sep := range seps {
				env["GIT_CONFIG_KEY_"+strconv.Itoa(n)] = "url." + scheme + "://" + target + sep + ".insteadOf"
				env["GIT_CONFIG_VALUE_"+strconv.Itoa(n)] = scheme + "://" + h + sep
				n++
			}
		}
	}
	if n == first {
		return nil
	}
	env["GIT_CONFIG_COUNT"] = strconv.Itoa(n)
	return env
}

// execMarker is the environment variable that tags every process of one Exec.
const execMarker = "KOJO_EXEC_ID"

// killScript kills every process whose environment carries the marker value
// in $1. It needs sh, tr, grep and /proc, which every image sbx accepts has.
const killScript = `for p in /proc/[0-9]*; do
  if tr '\0' '\n' <"$p/environ" 2>/dev/null | grep -qx "` + execMarker + `=$1"; then
    kill -KILL "${p#/proc/}" 2>/dev/null
  fi
done
exit 0`

// copyInScript extracts the tar stream on stdin into the directory $1.
const copyInScript = `mkdir -p "$1" && tar -xf - -C "$1"`
