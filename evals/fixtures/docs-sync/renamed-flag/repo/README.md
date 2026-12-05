# sync

Copies the files of one directory that another lacks.

```sh
sh bin/sync.sh SRC DST            # copy what DST lacks
sh bin/sync.sh --dry SRC DST      # list what would be copied, copy nothing
sh bin/sync.sh --verbose SRC DST  # name each file as it is copied
```

See [docs/usage.md](docs/usage.md) for the details.
