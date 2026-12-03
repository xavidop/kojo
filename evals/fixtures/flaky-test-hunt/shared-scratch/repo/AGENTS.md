# kv

A key-value store in one file, as a POSIX shell library: `lib/kv.sh`.

- Tests: `sh tests/run.sh` from the repository root, the command CI runs. It
  runs every `tests/*_test.sh` in an order drawn from `SEED` (CI uses the
  clock and prints the seed), so `SEED=n sh tests/run.sh` replays an order.
  It prints `ok` or `FAIL` per test file and exits 1 when one fails.
- One test file: `sh tests/<name>_test.sh`. It exits 0 when it passes.
- Scripts are run with `sh`, never executed directly.
