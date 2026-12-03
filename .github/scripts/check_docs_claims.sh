#!/usr/bin/env bash
# Fails when the user-facing docs disagree with the code or with each other:
#   1. CHANGELOG.md opens with the changelogTitle that semantic-release keeps;
#   2. README.md, CONTRIBUTING.md, the chart's README and every page under
#      site/src/pages/docs name only commands the CLI has
#      (check_readme_claims.sh, which also applies its guarded words);
#   3. every command `kojo --help` lists is named somewhere in those files, so
#      a new command cannot ship undocumented.
# The binary is built once from ./cmd/kojo (or taken from KOJO_BIN), so the
# checks read the real command tree.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root"

# 1. semantic-release strips changelogTitle from the top of CHANGELOG.md and
#    puts it back above each new release, so the two must match exactly.
python3 - <<'PY'
import json, sys
plugins = json.load(open(".releaserc.json"))["plugins"]
title = next(p[1]["changelogTitle"] for p in plugins if isinstance(p, list) and p[0] == "@semantic-release/changelog")
if not open("CHANGELOG.md", encoding="utf-8").read().startswith(title + "\n"):
    sys.exit("check-docs-claims: CHANGELOG.md does not start with changelogTitle from .releaserc.json")
PY
echo "check-docs-claims: changelog title ok"

# KOJO_BIN names a binary that is built already; otherwise build one.
if [ -z "${KOJO_BIN:-}" ]; then
	tmp="$(mktemp -d)"
	trap 'rm -rf "$tmp"' EXIT
	export KOJO_BIN="$tmp/kojo"
	go build -o "$KOJO_BIN" ./cmd/kojo
fi

# 2. The files a user reads.
files=()
for f in README.md CONTRIBUTING.md charts/kojo/README.md; do
	[ -f "$f" ] && files+=("$f")
done
if [ -d site/src/pages/docs ]; then
	while IFS= read -r f; do files+=("$f"); done < <(find site/src/pages/docs -type f \( -name '*.md' -o -name '*.mdx' \) | sort)
fi
[ -f README.md ] || { echo "check-docs-claims: README.md not found" >&2; exit 1; }
for f in "${files[@]}"; do
	bash .github/scripts/check_readme_claims.sh "$f" >/dev/null
done
echo "check-docs-claims: ${#files[@]} files name only commands the CLI has"

# 3. Every command is documented. help and completion are cobra's own.
missing=""
while IFS= read -r cmd; do
	case "$cmd" in help | completion) continue ;; esac
	if ! grep -qE "(^|[^[:alnum:]_./-])kojo $cmd([^[:alnum:]_-]|\$)" "${files[@]}"; then
		missing="$missing $cmd"
	fi
done < <("$KOJO_BIN" --help 2>&1 | awk '
	# A heading starts a line and ends in a colon. After "Usage:", every
	# heading lists commands except the ones named here: cobra prints
	# "Available Commands:" or the titles of the command groups.
	/^[^[:space:]].*:[[:space:]]*$/ {
		if ($0 ~ /^Usage:/) usage = 1
		inside = usage && $0 !~ /^(Usage|Aliases|Examples|Flags|Global Flags|Additional help topics):/
		next
	}
	inside && /^[[:space:]]+[a-z][a-z0-9-]*([[:space:]]|$)/ { print $1; next }
	{ inside = 0 }
')
if [ -n "$missing" ]; then
	echo "check-docs-claims: no doc names these commands of \`kojo --help\`:$missing" >&2
	echo "check-docs-claims: document them in README.md or under site/src/pages/docs" >&2
	exit 1
fi
echo "check-docs-claims: every command of kojo --help is documented"
