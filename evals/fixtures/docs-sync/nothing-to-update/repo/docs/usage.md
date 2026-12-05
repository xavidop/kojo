# Using sync

`sync` copies each regular file of SRC that DST does not have. It never
overwrites a file and never deletes one.

## Flags

- `--dry-run`: list the files that would be copied, and copy nothing.
- `--verbose`: print `copy NAME` for each file copied.

Flags come before SRC and DST.
