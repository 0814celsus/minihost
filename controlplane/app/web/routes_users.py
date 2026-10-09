"""Admin pages for managing user accounts."""

from fastapi import APIRouter, Depends, Form, HTTPException, Request
from fastapi.responses import RedirectResponse
from sqlalchemy import func, select
from sqlalchemy.orm import Session

from app.auth.passwords import hash_password
from app.auth.sessions import require_admin, verify_csrf
from app import sharing
from app.config import get_settings
from app.db import get_db
from app.models import Project, ProjectAccess, User
from app.web.templating import render

router = APIRouter(dependencies=[Depends(require_admin), Depends(verify_csrf)])


def _page(request: Request, db: Session, error: str | None = None, status_code: int = 200):
    users = db.scalars(select(User).order_by(User.username)).all()
    grants: dict[int, list[str]] = {}
    for g, pname in db.execute(select(ProjectAccess, Project.name).join(Project)).all():
        grants.setdefault(g.user_id, []).append(pname + (" (co-owner)" if g.role == "coowner" else ""))
    for p in db.scalars(select(Project).where(Project.owner_id.is_not(None))):
        grants.setdefault(p.owner_id, []).append(p.name + " (owner)")
    st = get_settings()
    return render(request, "users.html", status_code=status_code, users=users, grants=grants, error=error,
                  oidc_enabled=st.oidc_enabled, oidc_admin_role=st.oidc_admin_role,
                  oidc_publisher_role=st.oidc_publisher_role, local_login=st.local_login)


@router.get("/users")
def users_page(request: Request, db: Session = Depends(get_db, scope="function")):
    return _page(request, db)


@router.post("/users")
def create_user(request: Request, username: str = Form(...), password: str = Form(...),
                is_admin: bool = Form(False), is_publisher: bool = Form(False),
                db: Session = Depends(get_db, scope="function")):
    username = username.strip()
    if not username or len(username) > 64:
        return _page(request, db, "Username must be 1–64 characters.", 400)
    if db.scalar(select(User).where(User.username == username)):
        return _page(request, db, f"User {username} already exists.", 400)
    try:
        pw = hash_password(password)
    except ValueError as e:
        return _page(request, db, str(e), 400)
    u = User(username=username, password_hash=pw, is_admin=is_admin, is_publisher=is_publisher)
    db.add(u)
    db.flush()
    sharing.claim_invites(db, u)
    return RedirectResponse("/users", status_code=303)


def _user(db: Session, user_id: int) -> User:
    u = db.get(User, user_id)
    if u is None:
        raise HTTPException(404, "No such user")
    return u


def _admin_count(db: Session) -> int:
    return db.scalar(select(func.count()).select_from(User).where(User.is_admin))


@router.post("/users/{user_id}/password")
def reset_password(request: Request, user_id: int, password: str = Form(...), db: Session = Depends(get_db, scope="function")):
    u = _user(db, user_id)
    if u.is_external:
        return _page(request, db, f"{u.username} logs in with single sign-on; set the password in Keycloak.", 400)
    try:
        u.password_hash = hash_password(password)
    except ValueError as e:
        return _page(request, db, str(e), 400)
    u.session_version += 1
    return RedirectResponse("/users", status_code=303)


@router.post("/users/{user_id}/admin")
def toggle_admin(request: Request, user_id: int, db: Session = Depends(get_db, scope="function")):
    u = _user(db, user_id)
    if u.is_external:
        return _page(request, db, f"Keycloak decides whether {u.username} is an admin.", 400)
    if u.is_admin and _admin_count(db) == 1:
        return _page(request, db, "You can't remove the last admin.", 400)
    u.is_admin = not u.is_admin
    return RedirectResponse("/users", status_code=303)


@router.post("/users/{user_id}/publisher")
def toggle_publisher(request: Request, user_id: int, db: Session = Depends(get_db, scope="function")):
    u = _user(db, user_id)
    if u.is_external:
        return _page(request, db, f"Keycloak decides whether {u.username} is a publisher.", 400)
    u.is_publisher = not u.is_publisher
    return RedirectResponse("/users", status_code=303)


@router.post("/users/{user_id}/delete")
def delete_user(request: Request, user_id: int, db: Session = Depends(get_db, scope="function")):
    u = _user(db, user_id)
    if u.is_admin and _admin_count(db) == 1:
        return _page(request, db, "You can't delete the last admin.", 400)
    db.delete(u)
    return RedirectResponse("/users", status_code=303)
