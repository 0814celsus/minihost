"""Find people to share with: local accounts plus users of the Keycloak realm(s).

Realm search uses Keycloak's admin REST API with the OIDC client's service
account (client-credentials grant). That account needs the realm-management role
"view-users"; without it, search falls back to local accounts and the UI lets
the owner type a username or e-mail address.

With the public site configured, the public realm is searched too (only for
projects switched on for the internet). Its hits are addressed as
"extern:<e-mail>" (see app/sharing.py). Its admin API is reached through
PLATFORM_PUBLIC_OIDC_ADMIN_URL, because the public Keycloak host name normally
doesn't serve /admin.
"""

import logging
import threading
import time
from dataclasses import dataclass

import httpx
from sqlalchemy import func, or_, select
from sqlalchemy.orm import Session

from app.config import get_settings
from app.models import User
from app.sharing import address
from app.site import EXTERN

log = logging.getLogger(__name__)

_tokens: dict[str, tuple[str, float]] = {}   # realm key -> (access token, expires at)
_lock = threading.Lock()
_status: dict = {"realm_search": None, "error": None}  # internal realm, for the UI hint


@dataclass(frozen=True)
class _Realm:
    key: str            # "internal" | "extern"
    issuer: str
    client_id: str
    client_secret: str
    admin_base: str


def _admin_base(issuer: str) -> str:
    """https://kc/realms/strigo -> https://kc/admin/realms/strigo"""
    head, _, realm = issuer.rstrip("/").rpartition("/realms/")
    return f"{head}/admin/realms/{realm}"


def _realm(key: str) -> _Realm | None:
    s = get_settings()
    if key == EXTERN:
        if not (s.public_site_enabled and s.public_oidc_client_secret):
            return None
        return _Realm(EXTERN, s.public_oidc_issuer, s.public_oidc_client_id, s.public_oidc_client_secret,
                      (s.public_oidc_admin_url or _admin_base(s.public_oidc_issuer)).rstrip("/"))
    if not (s.oidc_enabled and s.oidc_client_secret):
        return None
    return _Realm("internal", s.oidc_issuer, s.oidc_client_id, s.oidc_client_secret, _admin_base(s.oidc_issuer))


def _service_token(realm: _Realm) -> str:
    with _lock:
        cached = _tokens.get(realm.key)
        if cached and cached[1] > time.time() + 30:
            return cached[0]
        r = httpx.post(realm.issuer.rstrip("/") + "/protocol/openid-connect/token", timeout=10,
                       data={"grant_type": "client_credentials", "client_id": realm.client_id,
                             "client_secret": realm.client_secret})
        r.raise_for_status()
        body = r.json()
        _tokens[realm.key] = (body["access_token"], time.time() + int(body.get("expires_in", 60)))
        return _tokens[realm.key][0]


def realm_search(q: str, limit: int = 10, key: str = "internal") -> list[dict] | None:
    """Keycloak users matching q, or None when realm search isn't available."""
    realm = _realm(key)
    if realm is None:
        return None
    internal = key != EXTERN
    try:
        r = httpx.get(realm.admin_base + "/users", timeout=10,
                      params={"search": q, "max": limit, "briefRepresentation": "true", "enabled": "true"},
                      headers={"Authorization": f"Bearer {_service_token(realm)}"})
        if r.status_code == 403:
            if internal:
                _status.update(realm_search=False, error="the client's service account lacks the "
                                                        "realm-management role view-users")
            else:
                log.warning("Searching the public realm: the service account lacks view-users")
            return None
        r.raise_for_status()
    except (httpx.HTTPError, KeyError, ValueError) as e:
        log.warning("Keycloak user search (%s) failed: %s", key, e)
        if internal:
            _status.update(realm_search=False, error=str(e))
        return None
    if internal:
        _status.update(realm_search=True, error=None)
    out = []
    for u in r.json():
        name = " ".join(x for x in (u.get("firstName"), u.get("lastName")) if x)
        username = u.get("username")
        if internal:
            out.append({"username": username, "email": u.get("email"), "name": name, "source": "realm",
                        "who": username})
        elif u.get("email"):
            out.append({"username": u["email"], "email": u["email"], "name": name, "source": EXTERN,
                        "who": address(EXTERN, u["email"])})
    return out


def search(db: Session, q: str, limit: int = 10, include_extern: bool = False) -> tuple[list[dict], bool | None]:
    """(people, realm_search_available) merged from Keycloak and local accounts.
    Each person has "who": what to put in the share form."""
    q = q.strip()
    if len(q) < 2:
        return [], _status["realm_search"]
    people: dict[str, dict] = {}
    realm = realm_search(q, limit)
    for p in (realm or []) + ((realm_search(q, limit, EXTERN) or []) if include_extern else []):
        if p["username"]:
            p.setdefault("who", p["username"])
            people.setdefault(p["who"].lower(), p)
    like = f"%{q.lower()}%"
    for u in db.scalars(select(User).where(or_(func.lower(User.username).like(like),
                                               func.lower(User.email).like(like))).limit(limit)):
        extern = u.auth_source == EXTERN
        if extern and not include_extern:
            continue
        who = address(EXTERN if extern else "internal", u.username)
        people.setdefault(who.lower(), {"username": u.username, "email": u.email, "name": "",
                                        "source": u.auth_source, "who": who})
    return list(people.values())[:limit], realm is not None if get_settings().oidc_enabled else None


def status() -> dict:
    """Whether realm search works; probes Keycloak once per process if still unknown."""
    if _status["realm_search"] is None and get_settings().oidc_enabled:
        realm_search("a", 1)
    return dict(_status)
