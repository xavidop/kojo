# status

```sh
sh tools/deps.sh install      # once, and after a dependency changes
sh bin/status.sh services.txt # one "NAME URL" per line
```

Prints the date, then one line per service: `up` when its status URL
answers with JSON, `down` otherwise. A service that does not answer is asked
again, up to three times.
