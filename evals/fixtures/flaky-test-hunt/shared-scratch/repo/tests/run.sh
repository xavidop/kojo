#!/bin/sh
# The test suite, as CI runs it: every tests/*_test.sh, in an order picked
# from SEED, so that tests cannot depend on running in a fixed order. CI
# takes the seed from the clock and prints it; `SEED=n sh tests/run.sh`
# runs the same order again. A run gives its tests one scratch directory,
# TEST_TMP, and removes it at the end. Run from the repository root.
set -u
seed=${SEED:-$(date +%s)}
TEST_TMP=$(mktemp -d)
export TEST_TMP
trap 'rm -rf "$TEST_TMP"' EXIT

# Draw the order with a linear congruential generator: the same seed gives
# the same order on every machine.
left=$(for t in tests/*_test.sh; do echo "$t"; done)
order=""
state=$seed
while [ -n "$left" ]; do
  count=$(printf '%s\n' "$left" | wc -l | tr -d ' ')
  state=$(((state * 1103515245 + 12345) % 2147483648))
  pick=$((state / 65536 % count + 1))
  order="$order $(printf '%s\n' "$left" | sed -n "${pick}p")"
  left=$(printf '%s\n' "$left" | sed "${pick}d")
done

fail=0
for t in $order; do
  if out=$(sh "$t" 2>&1); then
    echo "ok   $t"
  else
    echo "FAIL $t"
    printf '%s\n' "$out" | sed 's/^/     /'
    fail=1
  fi
done
echo "seed $seed: order$order"
exit "$fail"
