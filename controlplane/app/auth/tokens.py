"""Personal API tokens for scripts and Claude Code (`Authorization: Bearer plt_...`)."""

import hashlib
import secrets
from datetime import timedelta

from fastapi import Depends, HTTPException, Request
from sqlalchemy import select
from sqlalchemy.orm import Session

from app.db import get_db, utcnow
from app.models import ApiToken, User

PREFIX = "plt_"


def _hash(token: str) -> str:
    return hashlib.sha256(token.encode()).hexdigest()


def create_token(db: Session, user: User, name: str, days: int | None) -> tuple[str, ApiToken]:
    """Returns (plain token, row). The plain token is never stored."""
    plain = PREFIX + secrets.token_urlsafe(32)
    row = ApiToken(user_id=user.id, name=name.strip()[:64] or "token", token_hash=_hash(plain),
                   prefix=plain[:10], expires_at=utcnow() + timedelta(days=days) if days else None)
    db.add(row)
    db.flush()
    return plain, row


def user_for_token(db: Session, plain: str) -> User | None:
    row = db.scalar(select(ApiToken).where(ApiToken.token_hash == _hash(plain)))
    if row is None or (row.expires_at is not None and row.expires_at < utcnow()):
        return None
    row.last_used_at = utcnow()
    return row.user


def api_user(request: Request, db: Session = Depends(get_db, scope="function")) -> User:
    """API auth: bearer tokens only. Session cookies are deliberately not accepted
    here, so API routes need no CSRF protection."""
    auth = request.headers.get("authorization", "")
    scheme, _, token = auth.partition(" ")
    user = user_for_token(db, token.strip()) if scheme.lower() == "bearer" and token else None
    if user is None:
        raise HTTPException(401, "Missing, invalid or expired API token")
    return user


def api_admin(user: User = Depends(api_user)) -> User:
    if not user.is_admin:
        raise HTTPException(403, "This API needs an admin account")
    return user
