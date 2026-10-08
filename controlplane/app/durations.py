"""Parsing of human durations ("30m", "1h30m") and memory sizes ("2g")."""

import re

_DURATION_RE = re.compile(r"(\d+)\s*(s|m|h|d)")
_UNITS = {"s": 1, "m": 60, "h": 3600, "d": 86400}


def parse_duration(value: str | int) -> int:
    """Return seconds. Accepts ints (seconds) or strings like '90s', '30m', '1h30m'."""
    if isinstance(value, int):
        if value <= 0:
            raise ValueError("duration must be positive")
        return value
    s = value.strip().lower()
    if s.isdigit():
        return parse_duration(int(s))
    pos, total = 0, 0
    for m in _DURATION_RE.finditer(s):
        if s[pos:m.start()].strip():
            break
        total += int(m.group(1)) * _UNITS[m.group(2)]
        pos = m.end()
    if pos != len(s) or total <= 0:
        raise ValueError(f"invalid duration: {value!r} (use e.g. 90s, 30m, 1h30m)")
    return total


def parse_memory(value: str) -> str:
    """Validate a Docker memory limit like '512m' or '2g' and return it normalized."""
    s = value.strip().lower()
    if not re.fullmatch(r"\d+(k|m|g)", s):
        raise ValueError(f"invalid memory size: {value!r} (use e.g. 512m, 2g)")
    return s


def format_duration(seconds: float | None) -> str:
    if seconds is None:
        return "–"
    seconds = int(seconds)
    if seconds < 60:
        return f"{seconds}s"
    m, s = divmod(seconds, 60)
    if m < 60:
        return f"{m}m {s}s" if s else f"{m}m"
    h, m = divmod(m, 60)
    return f"{h}h {m}m" if m else f"{h}h"
