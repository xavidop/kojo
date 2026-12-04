#!/usr/bin/env bash
# Runs the end-to-end scenarios of test/e2e against the running dev stack
# (make e2e):
#
#   make dev-sbx      # or: scripts/dev-sbx.sh --docker, or make dev-kind
#   make e2e
#
# The scenarios drive kōjō from the outside, the way people do: a comment on
# a Forgejo issue that ends as a draft pull request, a Slack mention that gets
# a threaded reply, a day-2 change through the API that applies live and
# rolls back. Models are the recorded ones of testdata/recordings/dev.
#
# The dev scripts write where the stack is to .kojo/e2e.env; this script
# loads it (variables already in the environment win). For the kind stack the
# file also names the cluster, and the script forwards the three services to
# local ports while the tests run.
#
# A scenario skips itself when its variables are missing. So that a skip never
# passes for a test, this script fails when the stack is not described at
# all, when a scenario skipped, and when none ran.
#
#   scripts/e2e.sh [go test arguments...]   (for example: -run Slack -v)
#
# Needs go and jq; kubectl for the kind stack.
set -euo pipefail
cd "$(dirname "$0")/.."

die() { echo "e2e: $*" >&2; exit 1; }
command -v go >/dev/null || die "go is not installed"
command -v jq >/dev/null || die "jq is not installed"

env_file="${KOJO_E2E_ENV:-.kojo/e2e.env}"
if [ -f "$env_file" ]; then
	while IFS='=' read -r key value; do
		case "$key" in
			KOJO_E2E_*) [ -n "${!key:-}" ] || export "$key=$value" ;;
		esac
	done <"$env_file"
fi
for v in KOJO_E2E_URL KOJO_E2E_TOKEN KOJO_E2E_REPO KOJO_E2E_FORGEJO_URL KOJO_E2E_FORGEJO_TOKEN KOJO_E2E_BOT KOJO_E2E_SLACKMOCK_URL KOJO_E2E_SENTRY_SECRET; do
	[ -n "${!v:-}" ] || die "$v is not set and $env_file does not set it: start the stack first (make dev-sbx or make dev-kind)"
done

pids=()
out="$(mktemp)"
cleanup() {
	for p in "${pids[@]:-}"; do
		[ -z "$p" ] || kill "$p" 2>/dev/null || true
	done
	rm -f "$out"
}
trap cleanup EXIT

# The kind stack: its services are reachable through port-forwards only.
if [ -n "${KOJO_E2E_KUBECONFIG:-}" ]; then
	command -v kubectl >/dev/null || die "kubectl is not installed"
	ns="${KOJO_E2E_NAMESPACE:-kojo}"
	forward() { # <service> <service port> <url variable>
		local url="${!3}"
		kubectl --kubeconfig "$KOJO_E2E_KUBECONFIG" -n "$ns" port-forward "svc/$1" "${url##*:}:$2" >/dev/null 2>&1 &
		pids+=("$!")
	}
	forward kojo 8080 KOJO_E2E_URL
	forward forgejo 3000 KOJO_E2E_FORGEJO_URL
	forward slackmock 8090 KOJO_E2E_SLACKMOCK_URL
fi

ready=""
for _ in $(seq 1 60); do
	if curl -fsS -o /dev/null "$KOJO_E2E_URL/readyz" 2>/dev/null; then ready=1; break; fi
	sleep 1
done
[ -n "$ready" ] || die "kōjō does not answer on $KOJO_E2E_URL/readyz: is the stack up?"

echo "==> go test -tags e2e ./test/e2e/... (kōjō at $KOJO_E2E_URL)"
status=0
go test -tags e2e -count=1 -timeout 20m -json "$@" ./test/e2e/... >"$out" || status=$?
jq -rj 'select(.Action == "output") | .Output' "$out" 2>/dev/null || cat "$out"

passed="$(jq -s '[.[] | select(.Test != null and .Action == "pass") | select(.Test | contains("/") | not)] | length' "$out")"
skipped="$(jq -rs '[.[] | select(.Test != null and .Action == "skip") | .Test] | join(", ")' "$out")"
summary() {
	echo "### End to end: $1"
	echo
	echo "$passed scenario(s) passed${skipped:+; skipped: $skipped}."
}
report() {
	summary "$1"
	if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then summary "$1" >>"$GITHUB_STEP_SUMMARY"; fi
}
if [ "$status" -ne 0 ]; then
	report "FAILED"
	exit "$status"
fi
if [ -n "$skipped" ]; then
	report "NOT TESTED"
	die "scenarios skipped themselves: $skipped (see the reason above)"
fi
if [ "$passed" -eq 0 ]; then
	report "NOT TESTED"
	die "no scenario ran"
fi
report "passed"
