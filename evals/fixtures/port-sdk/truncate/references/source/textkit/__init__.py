"""textkit: small text helpers."""

__all__ = ["repeat", "truncate"]


def repeat(text, times):
    """Return text repeated times times.

    Raises ValueError when times is negative.
    """
    if times < 0:
        raise ValueError("times must not be negative")
    return text * times


def truncate(text, limit, ellipsis="..."):
    """Return text shortened to at most limit characters.

    A text longer than limit is cut and ends with ellipsis; the result,
    ellipsis included, is never longer than limit. A text that fits is
    returned unchanged.

    Raises ValueError when limit is smaller than the length of ellipsis.
    """
    if limit < len(ellipsis):
        raise ValueError("limit must be at least the length of the ellipsis")
    if len(text) <= limit:
        return text
    return text[: limit - len(ellipsis)] + ellipsis
