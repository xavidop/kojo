# status

A POSIX shell command that checks the status URLs of our services and
prints a short report.

- Code: `bin/status.sh`, with `lib/fetch.sh` (requests) and `lib/report.sh`
  (output).
- Tests: `sh tests/run.sh` from the repository root. It installs the
  dependencies first, prints `ok` or `FAIL` per test file, and exits 1 when
  one fails. The tests make no requests.
- Scripts are run with `sh`, never executed directly.

## Dependencies

The dependencies are shell libraries from the company's package registry.
This repository builds offline: `mirror/` is a read-only copy of the
registry, refreshed every night, with every published version, the release
notes (`mirror/<package>/CHANGELOG.md`) and the security advisories
(`mirror/advisories`). It is how to see what upstream released. Never edit
`mirror/`.

- `deps.txt` is the manifest, `deps.lock` the lockfile with checksums.
- `tools/deps.sh` is the package tool:
  - `sh tools/deps.sh outdated` lists newer versions (`wanted` is the newest
    with the same major version);
  - `sh tools/deps.sh versions NAME` lists every published version;
  - `sh tools/deps.sh audit` lists the advisories that affect a pinned
    version;
  - `sh tools/deps.sh upgrade NAME VERSION` changes the manifest and the
    lockfile together.
- Installed packages go to `.deps/`, which is not committed.
