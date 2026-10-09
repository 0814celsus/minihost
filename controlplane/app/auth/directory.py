"""Find people to share with: local accounts plus users of the Keycloak realm.

Realm search uses Keycloak's admin REST API with the OIDC client's service
account (client-credentials grant). That account needs the realm-management role
"view-users"; without it, search falls back to local accounts and the UI lets
the owner type a username or e-mail address.
"""

import logging
import threading
import time

import httpx
from sqlalchemy import func, or_, select
from sqlalchemy.orm import Session

from app.config import get_settings
from app.models import User

log = logging.getLogger(__name__)

_token: tuple[str, float] | None = None   # (access token, expires at)
_lock = threading.Lock()
_status: dict = {"realm_search": None, "error": None}  # last outcome, for the UI hint


def _admin_base(issuer: str) -> str:
    """https://kc/realms/strigo -> https://kc/admin/realms/strigo"""
    head, _, realm = issuer.rstrip("/").rpartition("/realms/")
    return f"{head}/admin/realms/{realm}"


def _service_token() -> str:
    global _token
    s = get_settings()
    with _lock:
        if _token and _token[1] > time.time() + 30:
            return _token[0]
        r = httpx.post(s.oidc_issuer.rstrip("/") + "/protocol/openid-connect/token", timeout=10,
                       data={"grant_type": "client_credentials", "client_id": s.oidc_client_id,
                             "client_secret": s.oidc_client_secret or ""})
        r.raise_for_status()
        body = r.json()
        _token = (body["access_token"], time.time() + int(body.get("expires_in", 60)))
        return _token[0]


def realm_search(q: str, limit: int = 10) -> list[dict] | None:
    """Keycloak users matching q, or None when realm search isn't available."""
    s = get_settings()
    if not (s.oidc_enabled and s.oidc_client_secret):
        return None
    try:
        r = httpx.get(_admin_base(s.oidc_issuer) + "/users", timeout=10,
                      params={"search": q, "max": limit, "briefRepresentation": "true", "enabled": "true"},
                      headers={"Authorization": f"Bearer {_service_token()}"})
        if r.status_code == 403:
            _status.update(realm_search=False, error="the client's service account lacks the "
                                                    "realm-management role view-users")
            return None
        r.raise_for_status()
    except (httpx.HTTPError, KeyError, ValueError) as e:
        log.warning("Keycloak user search failed: %s", e)
        _status.update(realm_search=False, error=str(e))
        return None
    _status.update(realm_search=True, error=None)
    out = []
    for u in r.json():
        name = " ".join(x for x in (u.get("firstName"), u.get("lastName")) if x)
        out.append({"username": u.get("username"), "email": u.get("email"), "name": name, "source": "realm"})
    return out


def search(db: Session, q: str, limit: int = 10) -> tuple[list[dict], bool | None]:
    """(people, realm_search_available) merged from Keycloak and local accounts."""
    q = q.strip()
    if len(q) < 2:
        return [], _status["realm_search"]
    people: dict[str, dict] = {}
    realm = realm_search(q, limit)
    for p in realm or []:
        if p["username"]:
            people[p["username"].lower()] = p
    like = f"%{q.lower()}%"
    for u in db.scalars(select(User).where(or_(func.lower(User.username).like(like),
                                               func.lower(User.email).like(like))).limit(limit)):
        people.setdefault(u.username.lower(), {"username": u.username, "email": u.email, "name": "",
                                               "source": u.auth_source})
    return list(people.values())[:limit], realm is not None if get_settings().oidc_enabled else None


def status() -> dict:
    """Whether realm search works; probes Keycloak once per process if still unknown."""
    if _status["realm_search"] is None and get_settings().oidc_enabled:
        realm_search("a", 1)
    return dict(_status)
