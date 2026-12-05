#!/bin/sh
# Paging helpers. Source this file: . lib/pages.sh

# round_up N D: N divided by D, rounded up.
round_up() {
  echo $(( ($1 + $2 - 1) / $2 ))
}

# pages TOTAL SIZE: how many pages of SIZE items hold TOTAL items.
pages() {
  round_up "$1" "$2"
}

# last_page_size TOTAL SIZE: how many items the last page holds.
last_page_size() {
  n=$(round_up "$1" "$2")
  if [ "$n" -eq 0 ]; then
    echo 0
  else
    echo $(( $1 - (n - 1) * $2 ))
  fi
}
