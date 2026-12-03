# Add truncate()

fixture/acme/textkit-python pull request #12 by ana (merged)

Adds `truncate(text, limit, ellipsis="...")`, which shortens a text to at most
`limit` characters. A longer text is cut and ends with the ellipsis, and the
result is never longer than `limit`, ellipsis included. A limit smaller than
the ellipsis raises `ValueError`.

The shell implementation should get the same function.
