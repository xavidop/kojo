#!/bin/sh
# kv_del.
. lib/kv.sh
KV_FILE=$(mktemp)
trap 'rm -f "$KV_FILE"' EXIT
fail=0

kv_set a 1
kv_set b 2
kv_del a
if kv_get a >/dev/null; then echo "kv_del a: a is still there"; fail=1; fi
[ "$(kv_get b)" = 2 ] || { echo "kv_del a removed b"; fail=1; }
kv_del missing || { echo "kv_del of a missing key failed"; fail=1; }
exit "$fail"
