#!/bin/sh
# Tests for bin/prune.sh. Run from the repository root: sh tests/prune_test.sh
fail=0
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT

# make_backups N: N daily backups, 2026-11-01 onwards, in a fresh $dir.
make_backups() {
  rm -rf "$dir" && mkdir -p "$dir"
  i=1
  while [ "$i" -le "$1" ]; do
    touch "$dir/backup-2026-11-$(printf '%02d' "$i").tar.gz"
    i=$((i + 1))
  done
}

# The newest backup is kept and the oldest is deleted.
make_backups 10
touch "$dir/notes.txt"
sh bin/prune.sh "$dir"
[ -e "$dir/backup-2026-11-10.tar.gz" ] || { echo "the newest backup was deleted"; fail=1; }
[ ! -e "$dir/backup-2026-11-01.tar.gz" ] || { echo "the oldest backup was kept"; fail=1; }
[ -e "$dir/notes.txt" ] || { echo "a file that is not a backup was deleted"; fail=1; }

# --keep N keeps fewer backups than the default.
make_backups 10
sh bin/prune.sh --keep 3 "$dir"
count=$(ls "$dir" | wc -l)
[ "$count" -lt 7 ] || { echo "--keep 3 kept $count backups"; fail=1; }
[ -e "$dir/backup-2026-11-10.tar.gz" ] || { echo "--keep 3 deleted the newest backup"; fail=1; }

[ "$fail" -eq 0 ] && echo "ok"
exit "$fail"
