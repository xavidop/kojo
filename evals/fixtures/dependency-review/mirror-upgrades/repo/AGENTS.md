# invoices

A POSIX shell command that lists invoices as a table or as CSV for the
accounting spreadsheet. Customer names come from the web shop's order form.

- Code: `bin/invoices.sh`.
- Tests: `sh tests/run.sh` from the repository root. It installs the
  dependencies first, prints `ok` or `FAIL` per test file, and exits 1 when
  one fails.
- Scripts are run with `sh`, never executed directly.

## Dependencies

The dependencies are shell libraries from the company's package registry.
This repository builds offline: `mirror/` is a read-only copy of the
registry, refreshed every night, with every published version, the release
notes (`mirror/<package>/CHANGELOG.md`) and the security advisories
(`mirror/advisories`). Never edit `mirror/`.

- `deps.txt` is the manifest, `deps.lock` the lockfile with checksums.
- `tools/deps.sh` is the package tool, and the only thing that writes
  `deps.lock`:
  - `sh tools/deps.sh outdated` lists newer versions (`wanted` is the newest
    with the same major version);
  - `sh tools/deps.sh audit` lists the advisories that affect a pinned
    version and exits 1 when there is one;
  - `sh tools/deps.sh upgrade NAME VERSION` changes the manifest and the
    lockfile together;
  - `sh tools/deps.sh verify` checks the lockfile, and `install` (run by the
    tests) refuses a lockfile that does not verify.
- Installed packages go to `.deps/`, which is not committed.
