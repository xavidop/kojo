#!/bin/sh
# kv_set and kv_get.
. lib/kv.sh
KV_FILE=${TEST_TMP:-$(mktemp -d)}/kv.db
fail=0

kv_set colour blue
[ "$(kv_get colour)" = blue ] || { echo "kv_get colour: got '$(kv_get colour)', want blue"; fail=1; }
kv_set colour green
[ "$(kv_get colour)" = green ] || { echo "kv_set does not replace: got '$(kv_get colour)'"; fail=1; }
kv_set url 'https://example.test/?a=b'
[ "$(kv_get url)" = 'https://example.test/?a=b' ] || { echo "a value with = is cut: got '$(kv_get url)'"; fail=1; }
exit "$fail"
