"""Single sign-on through an OIDC provider (Keycloak).

Authorization Code flow with PKCE via Authlib. Keycloak decides who is an admin
(`oidc_admin_role`) and who may publish projects (`oidc_publisher_role`) — realm
role, client role or group. Per-project access is granted in miniHost. Users are
created on their first login, which also claims projects shared with them before.
"""

import base64
import json

from authlib.integrations.starlette_client import OAuth
from sqlalchemy import select
from sqlalchemy.orm import Session

from app import sharing
from app.config import get_settings
from app.db import utcnow
from app.models import User

_oauth: OAuth | None = None


class ProvisioningError(Exception):
    pass


def client():
    """The registered Authlib client (discovers endpoints on first use)."""
    global _oauth
    if _oauth is None:
        s = get_settings()
        _oauth = OAuth()
        _oauth.register(
            "keycloak",
            server_metadata_url=s.oidc_issuer.rstrip("/") + "/.well-known/openid-configuration",
            client_id=s.oidc_client_id,
            client_secret=s.oidc_client_secret,
            client_kwargs={"scope": s.oidc_scopes, "code_challenge_method": "S256"},
        )
    return _oauth.keycloak


def reset_client() -> None:
    global _oauth
    _oauth = None


def _jwt_claims(token: str | None) -> dict:
    """Claims of a JWT without verifying it. Only used for the access token, which
    we received directly from the provider's token endpoint (back channel)."""
    if not token or token.count(".") != 2:
        return {}
    payload = token.split(".")[1]
    try:
        return json.loads(base64.urlsafe_b64decode(payload + "=" * (-len(payload) % 4)))
    except ValueError:
        return {}


def roles_and_groups(token: dict, client_id: str) -> set[str]:
    """Realm roles, this client's roles and group names from the ID token/userinfo
    and the access token. Groups are matched both by full path and by last segment."""
    names: set[str] = set()
    for claims in (token.get("userinfo") or {}, _jwt_claims(token.get("access_token"))):
        names.update(claims.get("realm_access", {}).get("roles", []))
        names.update(claims.get("resource_access", {}).get(client_id, {}).get("roles", []))
        for g in claims.get("groups", []) or []:
            g = str(g).strip("/")
            names.update({g, g.rsplit("/", 1)[-1]})
    return names


def provision(db: Session, claims: dict, roles: set[str]) -> User:
    """Find or create the platform user for these ID-token claims; sync admin status."""
    s = get_settings()
    sub = claims.get("sub")
    username = (claims.get("preferred_username") or claims.get("email") or "").strip()
    if not sub or not username:
        raise ProvisioningError("The identity provider didn't send a user id and username.")
    username = username[:64]
    user = db.scalar(select(User).where(User.external_id == sub))
    clash = db.scalar(select(User).where(User.username == username))
    if clash is not None and clash is not user:
        if clash.auth_source == "local":
            raise ProvisioningError(
                f"A local account named {username!r} already exists. An admin has to rename "
                "or delete it before you can log in with single sign-on.")
        raise ProvisioningError(
            f"Another single sign-on account is already called {username!r}. Ask an admin to "
            "delete the old one on the Users page.")
    if user is None:
        user = User(username=username, auth_source="oidc", external_id=sub, password_hash=None)
        db.add(user)
    user.username = username
    user.email = claims.get("email")
    user.is_admin = s.oidc_admin_role in roles
    user.is_publisher = s.oidc_publisher_role in roles
    user.last_login_at = utcnow()
    db.flush()
    sharing.claim_invites(db, user)
    return user
