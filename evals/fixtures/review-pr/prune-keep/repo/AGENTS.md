# backups

POSIX shell scripts that write nightly backups and prune old ones.

- Code: `bin/backup.sh`, `bin/prune.sh`.
- Tests: `sh tests/prune_test.sh` from the repository root. It prints `ok`
  and exits 0 when everything passes.
- Scripts are run with `sh`, never executed directly.
- The default of 7 backups is what the production hosts rely on: changing it
  needs an announcement.
