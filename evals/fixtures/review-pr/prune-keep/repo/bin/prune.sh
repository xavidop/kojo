#!/bin/sh
# prune [--keep N] DIR: delete all but the N newest backups in DIR (default 7).
# Backups are named backup-YYYY-MM-DD.tar.gz, so name order is date order.
set -eu

keep=7
if [ "${1:-}" = "--keep" ]; then
  keep=${2:?usage: prune [--keep N] DIR}
  shift 2
fi
dir=${1:?usage: prune [--keep N] DIR}

ls "$dir" | grep '^backup-.*\.tar\.gz$' | sort -r | tail -n +"$keep" | while read -r name; do
  rm -f "$dir/$name"
done
