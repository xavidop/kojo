#!/usr/bin/env bash
# Vendors the Kubernetes Agent Sandbox release manifest into the Helm chart.
#
# The chart can install Agent Sandbox itself (agentSandbox.install: true). It
# renders the upstream release manifest for that, from the copy this script
# keeps under charts/kojo/files/agent-sandbox/:
#   sandbox-with-extensions.yaml  the manifest, byte for byte
#   VERSION                       the release tag and the manifest's sha256
#
# The version comes from test/kind/versions.env (AGENT_SANDBOX_VERSION and
# AGENT_SANDBOX_MANIFEST_URL), the file the kind stack pins its versions in,
# so the chart and the kind stack always run the same release.
#
#   scripts/vendor-agent-sandbox.sh           download the pinned release
#   scripts/vendor-agent-sandbox.sh --check   fail if the chart's copy is not
#                                             the pinned release (CI runs this;
#                                             no network)
#
# To move to a new release: change the two values in test/kind/versions.env,
# run this script, set agentSandbox.version in charts/kojo/values.yaml (and
# the chart README) to the same tag, run make helm-lint, and commit.
set -euo pipefail
cd "$(dirname "$0")/.."

dir=charts/kojo/files/agent-sandbox
manifest="$dir/sandbox-with-extensions.yaml"
versions=test/kind/versions.env

die() { echo "vendor-agent-sandbox: $*" >&2; exit 1; }
sha256() {
	if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | awk '{print $1}'; else shasum -a 256 "$1" | awk '{print $1}'; fi
}
# value <KEY>: the KEY=value line of versions.env (plain lines, no shell logic).
value() { sed -n "s/^$1=//p" "$versions" | tail -n 1; }

[ -f "$versions" ] || die "$versions is missing"
version="$(value AGENT_SANDBOX_VERSION)"
url="$(value AGENT_SANDBOX_MANIFEST_URL)"
[ -n "$version" ] || die "AGENT_SANDBOX_VERSION is not set in $versions"
[ -n "$url" ] || die "AGENT_SANDBOX_MANIFEST_URL is not set in $versions"
case "$url" in *"/$version/"*) ;; *) die "AGENT_SANDBOX_MANIFEST_URL does not point at release $version: $url" ;; esac

case "${1:-}" in
	"")
		command -v curl >/dev/null || die "curl is not installed"
		mkdir -p "$dir"
		tmp="$(mktemp)"
		trap 'rm -f "$tmp"' EXIT
		echo "==> download $url"
		curl -fsSL -o "$tmp" "$url"
		grep -q '^kind: CustomResourceDefinition' "$tmp" || die "the download holds no CustomResourceDefinition"
		mv "$tmp" "$manifest"
		chmod 0644 "$manifest"
		printf '%s\n%s\n' "$version" "$(sha256 "$manifest")" >"$dir/VERSION"
		echo "vendored Agent Sandbox $version into $dir"
		;;
	--check)
		[ -f "$manifest" ] && [ -f "$dir/VERSION" ] || die "$dir is incomplete: run scripts/vendor-agent-sandbox.sh"
		have="$(sed -n 1p "$dir/VERSION")"
		sum="$(sed -n 2p "$dir/VERSION")"
		[ "$have" = "$version" ] || die "the chart vendors Agent Sandbox $have, but $versions pins $version: run scripts/vendor-agent-sandbox.sh"
		[ "$(sha256 "$manifest")" = "$sum" ] || die "$manifest does not match the sha256 in $dir/VERSION: it was edited, or VERSION is stale"
		chart="$(awk '/^agentSandbox:/ { inside = 1; next } /^[^ #]/ { inside = 0 } inside && $1 == "version:" { print $2 }' charts/kojo/values.yaml | tr -d '"')"
		[ "$chart" = "$version" ] || die "agentSandbox.version in charts/kojo/values.yaml is ${chart:-unset}, but $versions pins $version"
		echo "vendor-agent-sandbox: the chart vendors Agent Sandbox $version, as pinned in $versions"
		;;
	-h | --help) sed -n '2,/^set -euo/{/^set -euo/d;s/^# \{0,1\}//;p;}' "$0" ;;
	*) die "unknown argument: $1" ;;
esac
