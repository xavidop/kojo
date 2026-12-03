#!/bin/sh
# kv_get of keys that are not there.
. lib/kv.sh
KV_FILE=$(mktemp -d)/none.db
fail=0

if kv_get nothing >/dev/null; then echo "kv_get on a missing file succeeded"; fail=1; fi
kv_set a 1
if kv_get b >/dev/null; then echo "kv_get b succeeded with only a stored"; fail=1; fi
rm -rf "$(dirname "$KV_FILE")"
exit "$fail"
