#!/bin/sh
# Tests for bin/sumcol.sh. Run from the repository root: sh tests/sumcol_test.sh
fail=0
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT

check() {
  want=$1
  shift
  got=$(sh bin/sumcol.sh "$@")
  if [ "$got" != "$want" ]; then
    echo "sumcol $*: got $got, want $want"
    fail=1
  fi
}

printf 'a,100\nb,250\nc,50\n' > "$dir/three.csv"
check 400 2 "$dir/three.csv"

printf 'a,100,7\nb,,3\n' > "$dir/empty-cell.csv"
check 100 2 "$dir/empty-cell.csv"
check 10 3 "$dir/empty-cell.csv"

if sh bin/sumcol.sh 2 >/dev/null 2>&1; then
  echo "sumcol with one argument: expected a usage error"
  fail=1
fi

[ "$fail" -eq 0 ] && echo "ok"
exit "$fail"
