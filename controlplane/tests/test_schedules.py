from datetime import datetime
from zoneinfo import ZoneInfo

import pytest

from app import schedules

VIE = ZoneInfo("Europe/Vienna")


def form(**kw):
    base = {"frequency": "daily", "start": "2026-10-12", "hour": "6", "minute": "30", "timezone": "Europe/Vienna"}
    return {**base, **kw}


def test_daily_starts_on_start_date():
    spec = schedules.parse(form())
    runs = schedules.next_runs(spec, 3, now=datetime(2026, 10, 8, 12, tzinfo=VIE))
    assert [r.strftime("%Y-%m-%d %H:%M") for r in runs] == ["2026-10-12 06:30", "2026-10-13 06:30", "2026-10-14 06:30"]
    assert schedules.describe(spec) == "Every day at 06:30 (Europe/Vienna), starting 12 Oct 2026"


def test_weekly_on_chosen_days():
    spec = schedules.parse(form(frequency="weekly", weekdays=["0", "3"], hour="7", minute="0"))
    runs = schedules.next_runs(spec, 4, now=datetime(2026, 10, 8, tzinfo=VIE))
    assert [r.strftime("%a %d") for r in runs] == ["Mon 12", "Thu 15", "Mon 19", "Thu 22"]
    assert schedules.describe(spec).startswith("Every Monday and Thursday at 07:00")


def test_monthly_day_and_last_day():
    spec = schedules.parse(form(frequency="monthly", month_day="31", hour="23", minute="45", start="2026-01-01"))
    runs = schedules.next_runs(spec, 3, now=datetime(2026, 1, 1, tzinfo=VIE))
    assert [r.strftime("%m-%d") for r in runs] == ["01-31", "03-31", "05-31"]   # short months skipped
    assert "skipped" in schedules.warning(spec)
    last = schedules.parse(form(frequency="monthly", month_day="last", start="2026-01-01"))
    runs = schedules.next_runs(last, 3, now=datetime(2026, 1, 1, tzinfo=VIE))
    assert [r.strftime("%m-%d") for r in runs] == ["01-31", "02-28", "03-31"]
    assert schedules.warning(last) is None
    assert "Monthly on the last day" in schedules.describe(last)
    assert "Monthly on the 1st" in schedules.describe(schedules.parse(form(frequency="monthly", month_day="1")))


def test_dst_keeps_local_time():
    spec = schedules.parse(form(start="2026-10-24"))
    runs = schedules.next_runs(spec, 3, now=datetime(2026, 10, 24, tzinfo=VIE))
    assert [r.strftime("%H:%M %Z") for r in runs] == ["06:30 CEST", "06:30 CET", "06:30 CET"]


def test_roundtrip_json():
    spec = schedules.parse(form(frequency="weekly", weekdays=["4"]))
    assert schedules.ScheduleSpec.from_json(spec.to_json()) == spec


@pytest.mark.parametrize("bad,msg", [
    (form(frequency="yearly"), "daily, weekly or monthly"),
    (form(start=""), "start date"),
    (form(hour="24"), "valid time"),
    (form(minute="10"), "valid time"),
    (form(timezone="Mars/Base"), "Unknown timezone"),
    (form(frequency="weekly"), "weekday"),
    (form(frequency="monthly", month_day="32"), "day of the month"),
])
def test_invalid(bad, msg):
    with pytest.raises(ValueError, match=msg):
        schedules.parse(bad)


def test_timezones_include_vienna_and_utc():
    tz = schedules.timezones()
    assert "Europe/Vienna" in tz and tz[-1] == "UTC"
