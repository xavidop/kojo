#!/bin/sh
# Tests of bin/count.sh. Run from the repository root: sh tests/count_test.sh
set -e
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT

printf 'a\nb\na\n' > "$dir/three"
got=$(sh bin/count.sh "$dir/three")
[ "$got" = 3 ] || { echo "count: expected 3, got $got"; exit 1; }

: > "$dir/empty"
got=$(sh bin/count.sh "$dir/empty")
[ "$got" = 0 ] || { echo "count of an empty file: expected 0, got $got"; exit 1; }

echo ok
