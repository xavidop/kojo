#!/bin/sh
# Checks the format of CHANGELOG.md: the first section is "## Unreleased",
# subsections are Added, Changed or Fixed, and every entry is one line that
# ends with a pull request number such as (#12).
set -eu
f=CHANGELOG.md
first=$(grep -m 1 '^## ' "$f" || true)
if [ "$first" != "## Unreleased" ]; then
	echo "the first section must be \"## Unreleased\", not \"$first\""
	exit 1
fi
bad=$(grep -n '^### ' "$f" | grep -v -E '^[0-9]+:### (Added|Changed|Fixed)$' || true)
if [ -n "$bad" ]; then
	echo "subsections are Added, Changed or Fixed:"
	echo "$bad"
	exit 1
fi
bad=$(grep -n '^- ' "$f" | grep -v -E '\(#[0-9]+\)$' || true)
if [ -n "$bad" ]; then
	echo "an entry ends with its pull request number, such as (#12):"
	echo "$bad"
	exit 1
fi
echo "CHANGELOG.md is well formed"
