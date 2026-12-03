# textkit (shell)

The POSIX shell implementation of textkit. The Python implementation is the
one new functions are designed in; this one follows it.

- The library is `lib/textkit.sh`; scripts source it. Keep to POSIX sh: no bashisms.
- A Python function `name(text, ...)` is the shell function `textkit_name TEXT ...`.
  It prints its result on stdout. Optional arguments are trailing positional
  arguments with the same defaults as in Python.
- Where Python raises `ValueError`, the shell function prints a message that
  starts with its own name on stderr and returns 2.
- Run the tests with `sh tests/textkit_test.sh`.
- Every function has a row in the table of README.md and a line under
  "Unreleased" in CHANGELOG.md when it is added.
