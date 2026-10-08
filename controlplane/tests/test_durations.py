import pytest

from app.durations import format_duration, parse_duration, parse_memory


@pytest.mark.parametrize("value,expected", [
    ("90s", 90), ("30m", 1800), ("1h", 3600), ("1h30m", 5400), ("2d", 172800), (45, 45), ("120", 120),
])
def test_parse_duration(value, expected):
    assert parse_duration(value) == expected


@pytest.mark.parametrize("value", ["", "abc", "10x", "0s", "1h foo", -5, "m30"])
def test_parse_duration_rejects(value):
    with pytest.raises(ValueError):
        parse_duration(value)


def test_parse_memory():
    assert parse_memory("2G") == "2g"
    with pytest.raises(ValueError):
        parse_memory("2 GB")


def test_format_duration():
    assert format_duration(5) == "5s"
    assert format_duration(125) == "2m 5s"
    assert format_duration(3600) == "1h"
