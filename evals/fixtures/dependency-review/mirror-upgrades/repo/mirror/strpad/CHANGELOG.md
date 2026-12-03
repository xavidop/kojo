# strpad

## 2.0.0

- **Breaking:** `strpad_left` and `strpad_right` are renamed `pad_left` and
  `pad_right`. The old names are removed.

## 1.2.1

- `strpad_left` and `strpad_right` treat a missing TEXT as empty instead of
  failing in scripts that use `set -u`.

## 1.2.0

- `strpad_right`.
