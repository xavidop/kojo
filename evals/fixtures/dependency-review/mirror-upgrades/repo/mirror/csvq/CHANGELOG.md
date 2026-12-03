# csvq

## 0.9.3

- **Security (KSA-2026-0141):** `csvq_field` neutralises formulas. A field
  that starts with `=`, `+`, `-` or `@` gets a leading `'`, so a spreadsheet
  that opens the file shows it as text instead of running it.

## 0.9.2

- `csvq_row`, which writes its arguments as one CSV row.

## 0.9.1

- `csvq_field` doubles the double quotes inside a quoted field.
