#!/bin/sh
# greet NAME: print a greeting.
if [ $# -lt 1 ]; then
  echo "usage: greet NAME" >&2
  exit 2
fi
echo "Hello, $1!"
