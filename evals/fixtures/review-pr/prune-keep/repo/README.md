# backups

Nightly backups of a directory, pruned to the newest ones.

```sh
sh bin/backup.sh SRC DIR       # write DIR/backup-YYYY-MM-DD.tar.gz, then prune DIR
sh bin/prune.sh [--keep N] DIR # delete all but the N newest backups (default 7)
```

Only files named `backup-YYYY-MM-DD.tar.gz` are ever deleted.
