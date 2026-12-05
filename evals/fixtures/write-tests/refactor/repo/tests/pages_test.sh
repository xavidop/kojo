#!/bin/sh
# Tests of lib/pages.sh. Run from the repository root: sh tests/pages_test.sh
. lib/pages.sh

check() {
  [ "$2" = "$3" ] || { echo "$1: expected $3, got $2"; exit 1; }
}

check "pages 10 3" "$(pages 10 3)" 4
check "pages 9 3" "$(pages 9 3)" 3
check "pages 0 3" "$(pages 0 3)" 0
check "last_page_size 10 3" "$(last_page_size 10 3)" 1
check "last_page_size 9 3" "$(last_page_size 9 3)" 3
check "last_page_size 0 3" "$(last_page_size 0 3)" 0
echo ok
