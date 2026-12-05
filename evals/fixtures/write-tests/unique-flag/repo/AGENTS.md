# count

A POSIX shell tool that counts the lines of a file.

- Code: `bin/count.sh`. Run it with `sh`, never directly.
- Tests: one `tests/<name>_test.sh` per feature, run with `sh` from the
  repository root. Each prints `ok` and exits 0 when it passes.
- Temporary files go under `mktemp -d` and are removed when the test ends.
