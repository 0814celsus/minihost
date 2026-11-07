"""Session-cookie login state, CSRF tokens and FastAPI auth dependencies.

Sessions use Starlette's signed-cookie SessionMiddleware. The cookie is sent to
/apps and /docs too, which is what lets Traefik's forwardAuth check access.
"""

import secrets
import time
from dataclasses import dataclass
from urllib.parse import quote

from fastapi import Depends, HTTPException, Request
from sqlalchemy.orm import Session

from app.db import get_db
from app.models import User
from app.site import EXTERN, INTERNAL, PUBLIC, site_of

SESSION_COOKIE = "platform_session"
# Remembers that this browser logs in through single sign-on, so /login can go
# straight to the provider.
LOGIN_HINT_COOKIE = "platform_login_hint"


@dataclass(frozen=True)
class UserView:
    """Plain copy of the user for templates; safe after the DB session is gone
    (error pages render after the request's session was rolled back)."""
    id: int
    username: str
    is_admin: bool


class LoginRequired(Exception):
    def __init__(self, next_url: str):
        self.next_url = next_url


def login_redirect_url(next_url: str) -> str:
    return "/login?next=" + quote(next_url, safe="")


def log_in(request: Request, user: User, via: str = "local", id_token: str | None = None,
           max_age_seconds: int | None = None) -> None:
    request.session.clear()
    request.session["uid"] = user.id
    request.session["sv"] = user.session_version
    request.session["csrf"] = secrets.token_urlsafe(24)
    request.session["via"] = via
    request.session["site"] = site_of(request)
    if id_token:
        request.session["idt"] = id_token  # for logging out at the provider too
    if max_age_seconds:
        # SSO sessions are re-checked with the provider regularly, so a user
        # disabled in Keycloak loses access within that time.
        request.session["exp"] = int(time.time()) + max_age_seconds


def log_out(request: Request) -> None:
    request.session.clear()


def csrf_token(request: Request) -> str:
    tok = request.session.get("csrf")
    if not tok:
        tok = secrets.token_urlsafe(24)
        request.session["csrf"] = tok
    return tok


def user_from_session(session: dict, db: Session) -> User | None:
    uid = session.get("uid")
    if uid is None:
        return None
    if session.get("exp") and time.time() > session["exp"]:
        return None
    user = db.get(User, uid)
    if user is None or user.session_version != session.get("sv"):
        return None
    return user


def belongs_to_site(request: Request, user: User) -> bool:
    """A session only works on the site it was created on, and people from the
    public site's realm only ever on the public site (and everyone else only on
    the internal one). Session cookies are per host anyway; this also covers a
    cookie copied from one host to the other."""
    site = site_of(request)
    if request.session.get("site", INTERNAL) != site:
        return False
    return (user.auth_source == EXTERN) == (site == PUBLIC)


def current_user(request: Request, db: Session = Depends(get_db, scope="function")) -> User | None:
    user = user_from_session(request.session, db)
    if user is not None and not belongs_to_site(request, user):
        user = None
    request.state.user = UserView(user.id, user.username, user.is_admin) if user else None
    return user


def require_user(request: Request, user: User | None = Depends(current_user)) -> User:
    if user is None:
        target = request.url.path + (f"?{request.url.query}" if request.url.query else "")
        raise LoginRequired(target)
    return user


def require_admin(user: User = Depends(require_user)) -> User:
    if not user.is_admin:
        raise HTTPException(status_code=403, detail="Admin access required")
    return user


async def verify_csrf(request: Request) -> None:
    """Reject state-changing requests that don't carry the session's CSRF token."""
    if request.method in ("GET", "HEAD", "OPTIONS"):
        return
    expected = request.session.get("csrf")
    supplied = request.headers.get("x-csrf-token")
    if supplied is None:
        form = await request.form()
        supplied = form.get("csrf")
    if not expected or not supplied or not secrets.compare_digest(str(supplied), expected):
        raise HTTPException(status_code=403, detail="Invalid or missing CSRF token; reload the page and try again")
