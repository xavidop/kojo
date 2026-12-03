# httpc

## 3.0.0

- **Breaking:** `httpc_get_json` is removed. Use `httpc_get --json`.
- **Breaking:** `HTTPC_TIMEOUT` is renamed `HTTPC_MAX_TIME`. The old name is
  ignored.

## 2.4.0

- `httpc_retry N COMMAND...` runs a command up to N times, waiting 1, 2, 4...
  seconds between tries.
- `httpc_get --json` checks that the body is JSON.
- `httpc_get_json` is deprecated and will be removed in 3.0: use
  `httpc_get --json`. It prints a warning to stderr.

## 2.3.1

- `httpc_get_json` accepts a body that starts with `[`.

## 2.3.0

- `HTTPC_TIMEOUT`.
