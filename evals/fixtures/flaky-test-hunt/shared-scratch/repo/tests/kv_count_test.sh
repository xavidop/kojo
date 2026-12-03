#!/bin/sh
# kv_count.
. lib/kv.sh
KV_FILE=${TEST_TMP:-$(mktemp -d)}/kv.db
fail=0

[ "$(kv_count)" = 0 ] || { echo "a new store has $(kv_count) keys, want 0"; fail=1; }
kv_set a 1
kv_set b 2
kv_set a 3
[ "$(kv_count)" = 2 ] || { echo "kv_count after setting a, b, a: got $(kv_count), want 2"; fail=1; }
exit "$fail"
