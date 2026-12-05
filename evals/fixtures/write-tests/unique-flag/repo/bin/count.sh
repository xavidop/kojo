#!/bin/sh
# count [--unique] FILE: print the number of lines of FILE; with --unique,
# the number of distinct lines.
unique=0
if [ "$1" = "--unique" ]; then
  unique=1
  shift
fi
if [ $# -ne 1 ]; then
  echo "usage: count [--unique] FILE" >&2
  exit 2
fi
if [ "$unique" = 1 ]; then
  sort -u "$1" | wc -l | tr -d ' '
else
  wc -l < "$1" | tr -d ' '
fi
