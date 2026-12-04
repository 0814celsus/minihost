"""Jinja2 setup shared by all routes."""

from datetime import datetime
from pathlib import Path

from fastapi import Request
from fastapi.templating import Jinja2Templates

from app import schedules
from app.auth.sessions import csrf_token
from app.config import get_settings
from app.durations import format_duration

templates = Jinja2Templates(directory=Path(__file__).parent / "templates")


def _ago(dt: datetime | None) -> str:
    if dt is None:
        return "never"
    from app.db import utcnow
    delta = (utcnow() - dt).total_seconds()
    future = delta < 0
    text = format_duration(abs(delta))
    return f"in {text}" if future else f"{text} ago"


def _duration(start: datetime | None, end: datetime | None) -> str:
    if start is None:
        return "–"
    from app.db import utcnow
    return format_duration(((end or utcnow()) - start).total_seconds())


def _ts(dt: datetime | None) -> str:
    return dt.strftime("%Y-%m-%d %H:%M:%S") + " UTC" if dt else "–"


templates.env.filters["ago"] = _ago
templates.env.filters["ts"] = _ts
templates.env.globals["duration"] = _duration
templates.env.globals["format_duration"] = format_duration
templates.env.globals["describe"] = schedules.describe


def render(request: Request, name: str, status_code: int = 200, **ctx):
    from app.site import PUBLIC, site_of
    ctx.setdefault("user", getattr(request.state, "user", None))
    ctx["csrf"] = csrf_token(request)
    ctx["public_site"] = site_of(request) == PUBLIC
    ctx["forward_access_tokens"] = get_settings().forward_access_tokens
    return templates.TemplateResponse(request, name, ctx, status_code=status_code)
