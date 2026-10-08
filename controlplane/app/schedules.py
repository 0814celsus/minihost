"""Calendar-style schedules for reports: start date + time, then daily, weekly
(chosen weekdays) or monthly (a day of the month), in a chosen timezone.

A spec is stored as JSON on the report's Job and turned into an APScheduler
CronTrigger whose start_date is the chosen start day.
"""

import json
from dataclasses import asdict, dataclass, field
from datetime import date, datetime, timedelta
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError, available_timezones

from apscheduler.triggers.cron import CronTrigger

FREQUENCIES = ("daily", "weekly", "monthly")
WEEKDAYS = ("mon", "tue", "wed", "thu", "fri", "sat", "sun")
WEEKDAY_NAMES = ("Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday")
MINUTES = (0, 15, 30, 45)


@dataclass
class ScheduleSpec:
    frequency: str                      # daily | weekly | monthly
    start: str                          # ISO date of the first possible run
    hour: int
    minute: int = 0
    weekdays: list[int] = field(default_factory=list)   # 0 = Monday (weekly)
    month_day: int | str | None = None  # 1..31 or "last" (monthly)
    timezone: str = "UTC"

    def to_json(self) -> str:
        return json.dumps(asdict(self))

    @classmethod
    def from_json(cls, raw: str) -> "ScheduleSpec":
        return cls(**json.loads(raw))


def timezones() -> list[str]:
    return sorted(z for z in available_timezones() if "/" in z and not z.startswith(("Etc/", "SystemV/"))) + ["UTC"]


def parse(form: dict) -> ScheduleSpec:
    """Validate picker values (strings from a form) into a spec; ValueError on bad input."""
    frequency = form.get("frequency", "")
    if frequency not in FREQUENCIES:
        raise ValueError("Choose daily, weekly or monthly.")
    try:
        start = date.fromisoformat(form.get("start", ""))
    except ValueError:
        raise ValueError("Pick a start date.") from None
    if not 2000 <= start.year <= 2100:
        raise ValueError("Pick a start date between 2000 and 2100.")
    try:
        hour, minute = int(form.get("hour", "")), int(form.get("minute", "0"))
    except ValueError:
        raise ValueError("Pick a time.") from None
    if not 0 <= hour <= 23 or minute not in MINUTES:
        raise ValueError("Pick a valid time.")
    tz = form.get("timezone", "UTC")
    try:
        ZoneInfo(tz)
    except (ZoneInfoNotFoundError, ValueError):
        raise ValueError(f"Unknown timezone {tz!r}.") from None
    spec = ScheduleSpec(frequency=frequency, start=start.isoformat(), hour=hour, minute=minute, timezone=tz)
    if frequency == "weekly":
        raw = form.get("weekdays", [])
        days = sorted({int(d) for d in (raw if isinstance(raw, list) else [raw]) if str(d).isdigit()})
        if not days or any(d > 6 for d in days):
            raise ValueError("Pick at least one weekday.")
        spec.weekdays = days
    elif frequency == "monthly":
        raw = str(form.get("month_day", ""))
        if raw == "last":
            spec.month_day = "last"
        elif raw.isdigit() and 1 <= int(raw) <= 31:
            spec.month_day = int(raw)
        else:
            raise ValueError("Pick a day of the month.")
    return spec


def trigger(spec: ScheduleSpec) -> CronTrigger:
    tz = ZoneInfo(spec.timezone)
    start = datetime.combine(date.fromisoformat(spec.start), datetime.min.time(), tzinfo=tz)
    kwargs: dict = {"hour": spec.hour, "minute": spec.minute}
    if spec.frequency == "weekly":
        kwargs["day_of_week"] = ",".join(WEEKDAYS[d] for d in spec.weekdays)
    elif spec.frequency == "monthly":
        kwargs["day"] = str(spec.month_day)
    return CronTrigger(timezone=tz, start_date=start, **kwargs)


def next_runs(spec: ScheduleSpec, count: int = 5, now: datetime | None = None) -> list[datetime]:
    t = trigger(spec)
    now = now or datetime.now(ZoneInfo(spec.timezone))
    runs: list[datetime] = []
    prev = None
    while len(runs) < count:
        nxt = t.get_next_fire_time(prev, now if prev is None else prev + timedelta(seconds=1))
        if nxt is None:
            break
        runs.append(nxt)
        prev = nxt
    return runs


def _ordinal(n: int) -> str:
    suffix = "th" if 11 <= n % 100 <= 13 else {1: "st", 2: "nd", 3: "rd"}.get(n % 10, "th")
    return f"{n}{suffix}"


def describe(spec: ScheduleSpec) -> str:
    at = f"at {spec.hour:02d}:{spec.minute:02d}"
    if spec.frequency == "daily":
        when = "Every day"
    elif spec.frequency == "weekly":
        names = [WEEKDAY_NAMES[d] for d in spec.weekdays]
        when = "Every " + (names[0] if len(names) == 1 else ", ".join(names[:-1]) + " and " + names[-1])
    else:
        day = "last day" if spec.month_day == "last" else f"{_ordinal(int(spec.month_day))}"
        when = f"Monthly on the {day}"
    start = date.fromisoformat(spec.start).strftime("%-d %b %Y")
    return f"{when} {at} ({spec.timezone}), starting {start}"


def warning(spec: ScheduleSpec) -> str | None:
    if spec.frequency == "monthly" and spec.month_day not in (None, "last") and int(spec.month_day) > 28:
        return (f"Months without a {_ordinal(int(spec.month_day))} are skipped. "
                "Choose \"last day\" to run at the end of every month.")
    return None
