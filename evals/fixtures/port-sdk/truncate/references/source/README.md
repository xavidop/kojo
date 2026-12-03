# textkit (Python)

Small text helpers. The same library exists for POSIX sh.

## Usage

```python
import textkit

textkit.repeat("ab", 3)             # "ababab"
textkit.truncate("hello world", 8)  # "hello..."
```

## Functions

| Function | Returns |
|---|---|
| `repeat(text, times)` | `text` repeated `times` times. |
| `truncate(text, limit, ellipsis="...")` | `text` shortened to at most `limit` characters; a longer text is cut and ends with `ellipsis`. |

An invalid argument raises `ValueError`.
