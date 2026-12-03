# textkit (shell)

Small text helpers for POSIX sh. The same library exists for Python.

## Usage

```sh
. lib/textkit.sh
textkit_repeat ab 3   # ababab
```

## Functions

| Function | Prints |
|---|---|
| `textkit_repeat TEXT TIMES` | `TEXT` repeated `TIMES` times. |

A usage error prints a message on stderr and returns 2.
