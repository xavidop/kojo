#!/bin/sh
fail=0
check() {
  expected=$1
  shift
  got=$(sh bin/greet.sh "$@")
  if [ "$got" != "$expected" ]; then
    echo "greet $*: expected '$expected', got '$got'"
    fail=1
  fi
}
check "Hello, Ana!" Ana
exit $fail
