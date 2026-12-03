#!/bin/sh
# sumcol COLUMN FILE: print the sum of one column of a CSV file.
# Columns are numbered from 1. Empty cells count as 0. Amounts are whole
# numbers (cents).
set -eu

if [ $# -ne 2 ]; then
  echo "usage: sumcol COLUMN FILE" >&2
  exit 2
fi
col=$1
file=$2

total=0
while IFS= read -r line; do
  value=$(printf '%s\n' "$line" | cut -d, -f"$col")
  total=$((total + ${value:-0}))
done < "$file"
echo "$total"
