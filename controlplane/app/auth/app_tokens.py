"""Viewers' access tokens for apps that ask for them.

With PLATFORM_FORWARD_ACCESS_TOKENS on, every single sign-on login keeps the
provider's access and refresh token, encrypted, in `oidc_tokens`. The session
cookie only holds the row's random id: it has no room for the tokens. Apps whose
platform.toml sets `[app] forward_access_token = true` get the viewer's access
token in the X-Platform-Access-Token header (routes_auth.forward_auth), so they
can call other services as that person, e.g. PostgreSQL with OAuth.

Access tokens are short-lived (Keycloak: 5 minutes by default), so the token is
renewed with the refresh token shortly before it expires. Once the provider
refuses the refresh token (its session ended), the session has no token left
and forward_auth sends the browser through the login again. Logout deletes the
row; rows of expired sessions are purged at the next login.
"""

import logging
import secrets
import threading
from datetime import UTC, datetime, timedelta

import httpx
from sqlalchemy import delete
from sqlalchemy.orm import Session

from app.auth import oidc
from app.crypto import decrypt, encrypt
from app.db import session_scope, utcnow
from app.models import OidcToken, User

log = logging.getLogger(__name__)

SESSION_KEY = "tsid"
# Renew this long before the access token expires, so the app gets one that is
# still valid when it uses it a moment later.
REFRESH_MARGIN = timedelta(seconds=60)

# A page load sends several requests through forwardAuth at once; only one of
# them should refresh. A small fixed pool keeps memory bounded.
_locks = [threading.Lock() for _ in range(64)]
_token_endpoints: dict[str, str] = {}


class RefreshRejected(Exception):
    """The provider refused the refresh token: its session is over."""


def _lock(sid: str) -> threading.Lock:
    return _locks[hash(sid) % len(_locks)]


def _expiry(token: dict, now: datetime) -> datetime:
    """When the access token expires, in naive UTC like every other timestamp.
    Prefers the relative expires_in, which doesn't depend on the clocks agreeing."""
    try:
        return now + timedelta(seconds=int(token["expires_in"]))
    except (KeyError, TypeError, ValueError):
        pass
    exp = token.get("expires_at") or oidc._jwt_claims(token.get("access_token")).get("exp")
    try:
        return datetime.fromtimestamp(int(exp), UTC).replace(tzinfo=None)
    except (TypeError, ValueError, OverflowError):
        return now  # unknown: treat as expired, so it gets refreshed


def store(db: Session, user: User, token: dict, site: str, session_seconds: int) -> str | None:
    """Keep the tokens of a fresh login; returns the id for the session cookie."""
    access = token.get("access_token")
    if not access:
        return None
    now = utcnow()
    db.execute(delete(OidcToken).where(OidcToken.session_expires_at < now))
    refresh = token.get("refresh_token")
    sid = secrets.token_urlsafe(32)
    db.add(OidcToken(id=sid, user_id=user.id, site=site, access_token_enc=encrypt(access),
                     refresh_token_enc=encrypt(refresh) if refresh else None,
                     expires_at=_expiry(token, now),
                     session_expires_at=now + timedelta(seconds=session_seconds)))
    return sid


def discard(sid: str | None) -> None:
    if sid:
        with session_scope() as db:
            db.execute(delete(OidcToken).where(OidcToken.id == sid))


def access_token(sid: str | None, user_id: int) -> str | None:
    """A currently valid access token of this session, renewed if it is about to
    expire; None if there is none (or no longer one)."""
    if not sid:
        return None
    # Own DB session, opened under the lock: a request that waited for another
    # one's refresh then reads the renewed row, not an older snapshot.
    with _lock(sid), session_scope() as db:
        row = db.get(OidcToken, sid)
        if row is None or row.user_id != user_id:
            return None
        if row.expires_at - utcnow() <= REFRESH_MARGIN and row.refresh_token_enc:
            try:
                new = _refresh(row.site, decrypt(row.refresh_token_enc))
            except RefreshRejected as e:
                log.info("access token of user %s can't be renewed: %s", user_id, e)
                row.refresh_token_enc = None    # don't ask again for every request
                new = {}
            except (httpx.HTTPError, ValueError, KeyError) as e:
                log.warning("renewing an access token failed: %s", e)
                new = {}
            if new.get("access_token"):
                row.access_token_enc = encrypt(new["access_token"])
                if new.get("refresh_token"):    # Keycloak sends a new one each time
                    row.refresh_token_enc = encrypt(new["refresh_token"])
                row.expires_at = _expiry(new, utcnow())
        # a token that couldn't be renewed is still handed out while it is valid
        return decrypt(row.access_token_enc) if row.expires_at > utcnow() else None


def _token_endpoint(site: str, issuer: str) -> str:
    if site not in _token_endpoints:
        r = httpx.get(issuer.rstrip("/") + "/.well-known/openid-configuration", timeout=10)
        r.raise_for_status()
        _token_endpoints[site] = r.json()["token_endpoint"]
    return _token_endpoints[site]


def _refresh(site: str, refresh_token: str) -> dict:
    """Refresh-token grant at the provider that issued the token."""
    p = oidc.provider(site)
    if not p.enabled:
        raise RefreshRejected("single sign-on is no longer configured")
    data = {"grant_type": "refresh_token", "refresh_token": refresh_token, "client_id": p.client_id}
    if p.client_secret:
        data["client_secret"] = p.client_secret
    r = httpx.post(_token_endpoint(site, p.issuer), data=data, timeout=10)
    if r.status_code in (400, 401):     # invalid_grant: expired, revoked, session ended
        raise RefreshRejected(r.text[:200])
    r.raise_for_status()
    return r.json()
