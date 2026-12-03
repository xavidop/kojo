#!/usr/bin/env bash
# Runs the sandbox driver conformance suite (test/conformance) against one
# driver (make conformance [DRIVER=...]):
#
#   scripts/conformance.sh [fake|docker|k8s|sbx|e2b]   (default: fake)
#
#   fake    the default build: no build tag, nothing to install. It also runs
#           the e2b driver against an in-process E2B-compatible service.
#   docker  -tags integration, the tests named TestDocker*. Needs a Docker daemon.
#   k8s     -tags integration, the tests named TestK8s* (or TestKind*). Needs
#           the cluster of `make dev-kind`; KUBECONFIG defaults to its
#           kubeconfig, test/kind/.kubeconfig.
#   sbx     -tags integration, the tests named TestSBX* (or TestSbx*). Needs the
#           sbx CLI, signed in, on a host with hardware virtualization.
#   e2b     -tags integration, the tests named TestE2B*. Needs an
#           E2B-compatible service: E2B_API_KEY, and the other variables
#           test/conformance/e2b_real_test.go lists (the template, and the
#           address under which the service's sandboxes reach this machine,
#           without which the egress cases are skipped).
#
# The suite skips what a setup cannot do ("missing capability: ..."). So that
# a skip never passes for a test, the script:
#   - fails when no test of the driver ran at all;
#   - fails when a driver's whole test was skipped (Docker not usable, no
#     cluster, no sbx): the driver was not tested;
#   - lists the cases that skipped themselves, with the reason, and adds the
#     list to the job summary on GitHub Actions.
#
# Needs go and jq.
set -euo pipefail
cd "$(dirname "$0")/.."

die() { echo "conformance: $*" >&2; exit 1; }
command -v go >/dev/null || die "go is not installed"
command -v jq >/dev/null || die "jq is not installed"

driver="${1:-fake}"
args=(-count=1 -timeout 30m)
case "$driver" in
	fake) ;;
	docker) args+=(-tags integration -run '^TestDocker') ;;
	k8s)
		args+=(-tags integration -run '^Test(K8s|Kind)')
		export KUBECONFIG="${KUBECONFIG:-$PWD/test/kind/.kubeconfig}"
		;;
	sbx) args+=(-tags integration -run '^Test(SBX|Sbx)') ;;
	e2b) args+=(-tags integration -run '^TestE2B') ;;
	*) die "unknown driver $driver (fake, docker, k8s, sbx or e2b)" ;;
esac
# The suite may also read the driver's name.
export KOJO_CONFORMANCE_DRIVER="$driver"

out="$(mktemp)"
trap 'rm -f "$out"' EXIT
echo "==> go test ${args[*]} ./test/conformance/... ($driver driver)"
status=0
go test -json "${args[@]}" ./test/conformance/... >"$out" || status=$?
# The test output, as go test -v would print it.
jq -rj 'select(.Action == "output") | .Output' "$out" 2>/dev/null || cat "$out"

count() { jq -s "[.[] | select(.Test != null and .Action == \"$1\") | select(.Test | $2)] | length" "$out"; }
top='contains("/") | not'
sub='contains("/")'
passed="$(count pass "$top")"
top_skipped="$(jq -rs "[.[] | select(.Test != null and .Action == \"skip\") | select(.Test | $top) | .Test] | join(\", \")" "$out")"
sub_passed="$(count pass "$sub")"
# Each skipped case with the reason it printed.
skips="$(jq -rs '
	(map(select(.Action == "skip" and .Test != null) | .Test)) as $skipped
	| [.[] | select(.Action == "output" and .Test != null and (.Output | test("missing capability|SKIP|skip")))
	   | select(.Test as $t | $skipped | index($t))
	   | select(.Output | test("--- SKIP") | not)
	   | "- `\(.Test)`: \(.Output | gsub("^\\s+|\\s+$"; ""))"]
	| unique | .[]' "$out")"

summary() {
	echo "### Driver conformance ($driver): $1"
	echo
	echo "$passed tests and $sub_passed cases passed."
	if [ -n "$skips" ]; then
		echo
		echo "Skipped, with the reason given:"
		echo
		echo "$skips"
	fi
}
report() {
	summary "$1"
	if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then summary "$1" >>"$GITHUB_STEP_SUMMARY"; fi
}

if [ "$status" -ne 0 ]; then
	report "FAILED"
	exit "$status"
fi
if [ -n "$top_skipped" ]; then
	report "NOT TESTED"
	die "the $driver driver was not tested: $top_skipped skipped as a whole (see the reason above)"
fi
if [ "$passed" -eq 0 ]; then
	report "NOT TESTED"
	die "no test of the $driver driver ran: nothing in test/conformance matches it"
fi
report "passed"
