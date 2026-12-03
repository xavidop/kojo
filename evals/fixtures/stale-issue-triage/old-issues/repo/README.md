# notes

Plain-text notes from the shell.

```sh
echo "call the bank" | sh bin/notes.sh add todo
sh bin/notes.sh list
sh bin/notes.sh search bank
sh bin/notes.sh export --format json
```

Notes are kept in `~/.notes`, one `.txt` file per note. Set `NOTES_DIR` to
keep them somewhere else.
