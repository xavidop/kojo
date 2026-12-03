import pytest

import textkit


def test_repeat():
    assert textkit.repeat("ab", 3) == "ababab"
    assert textkit.repeat("ab", 0) == ""


def test_repeat_rejects_a_negative_count():
    with pytest.raises(ValueError):
        textkit.repeat("ab", -1)


def test_truncate_cuts_a_long_text():
    assert textkit.truncate("hello world", 8) == "hello..."


def test_truncate_keeps_a_text_that_fits():
    assert textkit.truncate("hello", 5) == "hello"
    assert textkit.truncate("", 3) == ""


def test_truncate_with_another_ellipsis():
    assert textkit.truncate("hello world", 6, ellipsis="~") == "hello~"
    assert textkit.truncate("hello world", 5, ellipsis="") == "hello"


def test_truncate_to_the_ellipsis_alone():
    assert textkit.truncate("hello world", 3) == "..."


def test_truncate_rejects_a_limit_below_the_ellipsis():
    with pytest.raises(ValueError):
        textkit.truncate("hello world", 2)
