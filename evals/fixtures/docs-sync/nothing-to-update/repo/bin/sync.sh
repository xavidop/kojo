#!/bin/sh
# sync [--dry-run] [--verbose] SRC DST: copy the files of SRC that DST lacks.
dry=0
verbose=0
while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) dry=1 ;;
    --verbose) verbose=1 ;;
    -*) echo "sync: unknown flag $1" >&2; exit 2 ;;
    *) break ;;
  esac
  shift
done
if [ $# -ne 2 ]; then
  echo "usage: sync [--dry-run] [--verbose] SRC DST" >&2
  exit 2
fi
src=$1
dst=$2
for f in "$src"/*; do
  [ -f "$f" ] || continue
  name=$(basename "$f")
  [ -e "$dst/$name" ] && continue
  if [ "$verbose" = 1 ] || [ "$dry" = 1 ]; then
    echo "copy $name"
  fi
  [ "$dry" = 1 ] || cp -p "$f" "$dst/$name"
done
