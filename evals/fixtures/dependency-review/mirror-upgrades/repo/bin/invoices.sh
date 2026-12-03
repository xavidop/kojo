#!/bin/sh
# invoices [--csv] FILE: list the invoices in FILE, one per line as
# NUMBER|CUSTOMER|AMOUNT (cents), as an aligned table or, with --csv, as CSV
# for the accounting spreadsheet. Logs a summary line to stderr.
set -eu

deps=$(dirname "$0")/../.deps
. "$deps/strpad.sh"
. "$deps/csvq.sh"
. "$deps/logfmt.sh"

csv=0
if [ "${1:-}" = "--csv" ]; then
  csv=1
  shift
fi
file=${1:?usage: invoices [--csv] FILE}

count=0
while IFS='|' read -r number customer amount; do
  if [ "$csv" -eq 1 ]; then
    printf '%s,%s,%s\n' "$number" "$(csvq_field "$customer")" "$amount"
  else
    printf '%s  %s  %s\n' "$(strpad_right 8 "$number")" "$(strpad_right 24 "$customer")" "$(strpad_left 10 "$amount")"
  fi
  count=$((count + 1))
done < "$file"
logfmt_kv event invoices.listed count "$count" format "$([ "$csv" -eq 1 ] && echo csv || echo table)" >&2
