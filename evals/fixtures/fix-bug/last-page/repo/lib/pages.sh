#!/bin/sh
# pages TOTAL SIZE: print how many pages TOTAL items need at SIZE per page.
total=$1
size=$2
if [ -z "$total" ] || [ -z "$size" ] || [ "$size" -le 0 ]; then
  echo "usage: pages TOTAL SIZE" >&2
  exit 2
fi
echo $(( total / size ))
