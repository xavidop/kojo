#!/bin/sh
# Fails when the docs name a flag no script takes: every --flag in README.md
# and docs/*.md must appear as a case label "--flag)" in bin/*.sh.
status=0
for flag in $(cat README.md docs/*.md | grep -o -- '--[a-z][a-z-]*' | sort -u); do
  if ! grep -qF -- "$flag)" bin/*.sh; then
    echo "the docs name $flag, which no script in bin/ takes"
    status=1
  fi
done
[ "$status" = 0 ] && echo ok
exit $status
