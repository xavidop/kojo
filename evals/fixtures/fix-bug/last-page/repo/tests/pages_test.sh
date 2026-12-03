#!/bin/sh
# Each case: total, size, expected pages.
fail=0
check() {
  got=$(sh lib/pages.sh "$1" "$2")
  if [ "$got" != "$3" ]; then
    echo "pages $1 $2: expected $3, got $got"
    fail=1
  fi
}
check 9 3 3
check 10 3 4
check 1 3 1
check 0 3 0
exit $fail
