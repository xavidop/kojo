#!/bin/sh
# Tests for bin/slug.sh. Run from the repository root: sh tests/slug_test.sh
fail=0

check() {
  got=$(sh bin/slug.sh "$2")
  if [ "$got" != "$1" ]; then
    echo "slug '$2': got '$got', want '$1'"
    fail=1
  fi
}

check "hello-world" "Hello World"
check "spaces" "  spaces  "
check "a-b" "a -- b"
check "cafe-menu" "Cafe: Menu!"

[ "$fail" -eq 0 ] && echo "ok"
exit "$fail"
