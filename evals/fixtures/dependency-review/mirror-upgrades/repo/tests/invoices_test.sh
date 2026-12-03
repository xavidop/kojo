#!/bin/sh
# Tests for bin/invoices.sh. tests/run.sh installs the dependencies first.
fail=0
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT

printf '%s\n' 'INV-1|Acme, Inc.|125000' 'INV-2|Bob "The Builder"|4999' > "$dir/in.txt"

got=$(sh bin/invoices.sh --csv "$dir/in.txt" 2>/dev/null)
want='INV-1,"Acme, Inc.",125000
INV-2,"Bob ""The Builder""",4999'
if [ "$got" != "$want" ]; then
  printf 'csv: got\n%s\nwant\n%s\n' "$got" "$want"
  fail=1
fi

got=$(sh bin/invoices.sh "$dir/in.txt" 2>/dev/null)
want='INV-1     Acme, Inc.                    125000
INV-2     Bob "The Builder"               4999'
if [ "$got" != "$want" ]; then
  printf 'table: got\n%s\nwant\n%s\n' "$got" "$want"
  fail=1
fi

log=$(sh bin/invoices.sh "$dir/in.txt" 2>&1 >/dev/null)
if [ "$log" != "event=invoices.listed count=2 format=table" ]; then
  echo "log line: got $log"
  fail=1
fi
exit "$fail"
