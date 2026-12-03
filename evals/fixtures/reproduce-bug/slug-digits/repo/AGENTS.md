# slug

A POSIX shell command that turns page titles into URL slugs.

- Code: `bin/slug.sh`.
- Tests live in `tests/`, one file per behaviour, each runnable on its own
  from the repository root: `sh tests/<name>_test.sh`. A test file prints
  `ok` and exits 0 when it passes, and prints what differs and exits 1 when
  it fails.
- All tests: `for t in tests/*_test.sh; do sh "$t" || exit 1; done`.
- Scripts are run with `sh`, never executed directly.
