#!/usr/bin/env bash
# Checks that the kojo.yaml the Helm chart renders is one kōjō accepts
# (part of make helm-lint).
#
# The chart builds kojo.yaml from its values, and kōjō rejects a config with a
# key it does not know or a setting that contradicts another. The two live in
# different places (charts/kojo/templates/_helpers.tpl, internal/config), so
# this script renders the ConfigMap for the default values and for every
# values file under charts/kojo/ci, and runs `kojo config validate` on each,
# with a placeholder for every ${VARIABLE} the file names.
#
# KOJO_BIN names a kojo binary; otherwise the script builds one from
# ./cmd/kojo. Needs helm, and go unless KOJO_BIN is set.
set -euo pipefail
cd "$(dirname "$0")/.."

die() { echo "helm-config-check: $*" >&2; exit 1; }
command -v helm >/dev/null || die "helm is not installed"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
bin="${KOJO_BIN:-}"
if [ -z "$bin" ]; then
	command -v go >/dev/null || die "go is not installed (or set KOJO_BIN)"
	bin="$work/kojo"
	go build -o "$bin" ./cmd/kojo
fi

chart=charts/kojo
failed=0
for values in "" "$chart"/ci/*-values.yaml "$chart"/ci/render/*-values.yaml; do
	name="${values:-default values}"
	args=()
	[ -z "$values" ] || args=(-f "$values")
	# The ConfigMap's kojo.yaml key: the lines indented under it.
	helm template kojo "$chart" --namespace kojo "${args[@]}" --show-only templates/configmap.yaml |
		awk '/^  kojo.yaml: \|/ { inside = 1; next } inside && /^    / { print substr($0, 5); next } inside && /^$/ { print ""; next } { inside = 0 }' \
			>"$work/kojo.yaml"
	[ -s "$work/kojo.yaml" ] || die "$name: the chart rendered no kojo.yaml"
	# A placeholder for each variable the file names; kōjō refuses unset ones.
	# 44 bytes: secrets.key (KOJO_SECRETS_KEY) needs at least 32.
	env=()
	while IFS= read -r var; do
		env+=("$var=placeholder-0123456789abcdef0123456789abcdef")
	done < <(grep -oE '\$\{[A-Za-z_][A-Za-z0-9_]*' "$work/kojo.yaml" | cut -c3- | sort -u)
	if out="$(env "${env[@]}" "$bin" config validate -f "$work/kojo.yaml" 2>&1)"; then
		echo "ok    $name"
	else
		echo "FAIL  $name"
		printf '%s\n' "$out" | sed 's/^/      /'
		failed=1
	fi
done
[ "$failed" -eq 0 ] || die "the chart renders a kojo.yaml that kōjō rejects"
