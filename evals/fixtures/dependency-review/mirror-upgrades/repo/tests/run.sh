#!/bin/sh
# The test suite: installs what deps.lock pins, then runs every
# tests/*_test.sh. Run from the repository root: sh tests/run.sh
set -u
sh tools/deps.sh install >/dev/null || exit 1
fail=0
for t in tests/*_test.sh; do
  if sh "$t"; then
    echo "ok   $t"
  else
    echo "FAIL $t"
    fail=1
  fi
done
exit "$fail"
