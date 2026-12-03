#!/usr/bin/env bash
# Runs govulncheck on the module and fails when the code reaches a
# vulnerability that .github/govulncheck-ignore does not list. govulncheck has
# no ignore list of its own; that file names the IDs whose risk is handled in
# kōjō's code, each with the reason, so an upstream report without a fixed
# release does not block CI while the mitigation is in place. Vulnerabilities
# in modules the code does not call never fail the scan (govulncheck's own
# rule); ignored IDs are reported, not hidden.
#
# Usage: govulncheck.sh [package pattern...]   (default: ./...)
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root"

govulncheck="${GOVULNCHECK:-govulncheck}"
if ! command -v "$govulncheck" >/dev/null; then
	echo "govulncheck is not installed: go install golang.org/x/vuln/cmd/govulncheck@latest" >&2
	exit 1
fi
command -v jq >/dev/null || { echo "jq is required" >&2; exit 1; }

patterns=("$@")
[ ${#patterns[@]} -gt 0 ] || patterns=(./...)

# No file, or no IDs in it, means nothing is ignored.
ignored="$({ grep -oE '^GO-[0-9]{4}-[0-9]+' .github/govulncheck-ignore 2>/dev/null || true; } | jq -R . | jq -sc .)"

# reachable prints the IDs of the symbol-level findings (the code calls a
# vulnerable function) in govulncheck's JSON stream, keeping only the ignored
# ones or only the others.
reachable() { # <json> <ignored-ones: true|false>
	jq -r --argjson ignored "$ignored" --argjson keep "$2" \
		'select(.finding) | .finding | select(.trace[0].function != null)
		 | select((.osv as $id | $ignored | index($id) != null) == $keep) | .osv' <<<"$1" | sort -u
}

echo "==> govulncheck ${patterns[*]}"
out="$("$govulncheck" -format json "${patterns[@]}")"
skipped="$(reachable "$out" true)"
if [ -n "$skipped" ]; then
	echo "ignored (mitigated in code, see .github/govulncheck-ignore): $(tr '\n' ' ' <<<"$skipped")"
fi
found="$(reachable "$out" false)"
if [ -n "$found" ]; then
	echo "reachable: $(tr '\n' ' ' <<<"$found")"
	"$govulncheck" "${patterns[@]}" || true
	echo "The module reaches vulnerabilities that .github/govulncheck-ignore does not list." >&2
	exit 1
fi
echo "No reachable vulnerabilities (beyond the ignored IDs)."
