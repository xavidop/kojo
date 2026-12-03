#!/bin/sh
# Tests for bin/notes.sh. Run from the repository root: sh tests/notes_test.sh
fail=0
NOTES_DIR=$(mktemp -d)
export NOTES_DIR
trap 'rm -rf "$NOTES_DIR"' EXIT

echo "call the bank" | sh bin/notes.sh add todo
[ "$(sh bin/notes.sh list | wc -l | tr -d ' ')" = 1 ] || { echo "list: want one note"; fail=1; }
sh bin/notes.sh search BANK | grep -q todo || { echo "search is not case-insensitive"; fail=1; }
case $(sh bin/notes.sh export --format json) in
  '[{"name":"'*'-todo","text":"call the bank"}]') ;;
  *) echo "export json: got $(sh bin/notes.sh export --format json)"; fail=1 ;;
esac
[ "$fail" -eq 0 ] && echo "ok"
exit "$fail"
