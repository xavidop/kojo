#!/bin/sh
# Run from the repository root: sh tests/textkit_test.sh
. lib/textkit.sh
fail=0

# check EXPECTED COMMAND...: the command prints EXPECTED.
check() {
  expected=$1
  shift
  got=$("$@")
  if [ "$got" != "$expected" ]; then
    echo "$*: expected '$expected', got '$got'"
    fail=1
  fi
}

# check_error COMMAND...: the command is a usage error (status 2).
check_error() {
  "$@" >/dev/null 2>&1
  status=$?
  if [ "$status" -ne 2 ]; then
    echo "$*: expected status 2, got $status"
    fail=1
  fi
}

check "ababab" textkit_repeat ab 3
check "" textkit_repeat ab 0
check_error textkit_repeat ab -1
check_error textkit_repeat ab

exit $fail
