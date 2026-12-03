#!/usr/bin/env bash
# Writes the third-party license files from the modules the kojo binary links
# (make notices):
#   THIRD_PARTY_LICENSES.csv  module, license URL, license name
#   THIRD_PARTY_NOTICES.md    every license text, once per distinct text with
#                             the modules it covers, then the NOTICE files the
#                             Apache-2.0 license asks a distribution to carry.
# Both come from one go-licenses report of ./cmd/kojo. Needs go-licenses and
# git. The release ships both files in the archives and in the image, so run
# this after a dependency change and commit the result.
set -euo pipefail
cd "$(dirname "$0")/.."

command -v go-licenses >/dev/null || {
	echo "go-licenses is not installed: go install github.com/google/go-licenses@latest" >&2
	exit 1
}

work=$(mktemp -d)
cleanup() {
	rm -f "$work/report.tpl" "$work/rows.tsv" "$work/keyed.tsv"
	rmdir "$work"
}
trap cleanup EXIT

# One tab-separated row per module: name, version, license, URL, license file.
printf '{{ range . }}{{ .Name }}\t{{ .Version }}\t{{ .LicenseName }}\t{{ .LicenseURL }}\t{{ .LicensePath }}\n{{ end }}' >"$work/report.tpl"
go-licenses report ./cmd/kojo --ignore github.com/xavidop/kojo --template "$work/report.tpl" 2>/dev/null |
	LC_ALL=C sort >"$work/rows.tsv"
[ -s "$work/rows.tsv" ] || { echo "notices: go-licenses reported no modules" >&2; exit 1; }

# go-licenses leaves the path empty for a license text it does not classify
# (MIT No Attribution, for one). Such a row gets the license file of its
# module and the name its first line gives; a module with no license file
# at all stops the script.
while IFS=$'\t' read -r name version license url path; do
	if [ -z "$path" ]; then
		IFS=$'\t' read -r mod dir < <(go list -f '{{.Module.Path}}{{"\t"}}{{.Module.Dir}}' "$name")
		for f in LICENSE LICENSE.md LICENSE.txt COPYING; do
			[ -f "$dir/$f" ] && { path="$dir/$f"; break; }
		done
		[ -n "$path" ] || { echo "notices: no license file for $name ($mod $version)" >&2; exit 1; }
		case "$(head -n 1 "$path" | tr -d '\r')" in
		"MIT No Attribution") license=MIT-0 ;;
		esac
		case "$mod" in
		github.com/*) url="https://$mod/blob/$version/$(basename "$path")" ;;
		esac
	fi
	printf '%s\t%s\t%s\t%s\t%s\n' "$name" "$version" "$license" "$url" "$path"
done <"$work/rows.tsv" >"$work/rows.fixed" && mv "$work/rows.fixed" "$work/rows.tsv"

awk -F'\t' '{ printf "%s,%s,%s\n", $1, $4, $3 }' "$work/rows.tsv" >THIRD_PARTY_LICENSES.csv

# The same rows, keyed by the license text's hash, so identical texts group.
# shellcheck disable=SC2034 # url is a column of the row, unused here
while IFS=$'\t' read -r name version license url path; do
	hash=$(git hash-object "$path")
	printf '%s\t%s\t%s\t%s\t%s\n' "$license" "$hash" "$name" "$version" "$path"
done <"$work/rows.tsv" | LC_ALL=C sort -t$'\t' -k1,1 -k2,2 -k3,3 >"$work/keyed.tsv"

module() { # name version
	if [ -n "$2" ]; then printf '%s %s' "$1" "$2"; else printf '%s' "$1"; fi
}

{
	echo "# Third-party notices"
	echo
	echo "The kojo binary links the Go modules below. Each license text appears once,"
	echo "with the modules it covers, followed by the NOTICE files of the modules that"
	echo "ship one. \`make notices\` regenerates this file and THIRD_PARTY_LICENSES.csv."
	echo
	echo "## Licenses"
	prev=""
	members=""
	text=""
	flush() {
		[ -n "$prev" ] || return 0
		echo
		echo "### ${prev%%$'\t'*}"
		echo
		echo "Covers: $members."
		echo
		echo '```text'
		sed -e 's/[[:space:]]*$//' "$text"
		echo '```'
	}
	while IFS=$'\t' read -r license hash name version path; do
		key="$license"$'\t'"$hash"
		if [ "$key" != "$prev" ]; then
			flush
			prev="$key"
			members="$(module "$name" "$version")"
			text="$path"
		else
			members="$members, $(module "$name" "$version")"
		fi
	done <"$work/keyed.tsv"
	flush

	echo
	echo "## NOTICE files"
	# shellcheck disable=SC2034 # license and url are columns of the row, unused here
	while IFS=$'\t' read -r name version license url path; do
		dir=$(dirname "$path")
		for n in NOTICE NOTICE.txt NOTICE.md; do
			if [ -f "$dir/$n" ]; then
				echo
				echo "### $(module "$name" "$version")"
				echo
				echo '```text'
				sed -e 's/[[:space:]]*$//' "$dir/$n"
				echo '```'
				break
			fi
		done
	done <"$work/rows.tsv"
} >THIRD_PARTY_NOTICES.md

echo "THIRD_PARTY_LICENSES.csv: $(wc -l <THIRD_PARTY_LICENSES.csv | tr -d ' ') modules"
echo "THIRD_PARTY_NOTICES.md: $(grep -c '^### ' THIRD_PARTY_NOTICES.md | tr -d ' ') sections, $(wc -c <THIRD_PARTY_NOTICES.md | tr -d ' ') bytes"
