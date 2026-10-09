"""Sharing projects with other users (viewer / co-owner), including people who
haven't logged in yet (stored as invites and claimed at their first login)."""

from sqlalchemy import func, or_, select
from sqlalchemy.orm import Session

from app.models import Project, ProjectAccess, ProjectInvite, User

ROLES = ("viewer", "coowner")
ROLE_LABELS = {"viewer": "Viewer", "coowner": "Co-owner", "owner": "Owner"}


class SharingError(ValueError):
    pass


def find_user(db: Session, who: str) -> User | None:
    who = who.strip().lower()
    return db.scalar(select(User).where(or_(func.lower(User.username) == who, func.lower(User.email) == who)))


def share(db: Session, project: Project, who: str, role: str, by: User | None) -> str:
    """Grant `role` to a user (by username or e-mail). Returns 'granted' or 'invited'."""
    who = who.strip()
    if role not in ROLES:
        raise SharingError("Choose viewer or co-owner.")
    if not who or len(who) > 255:
        raise SharingError("Enter a username or e-mail address.")
    user = find_user(db, who)
    if user is None:
        invite = db.scalar(select(ProjectInvite).where(ProjectInvite.project_id == project.id,
                                                       ProjectInvite.username == who.lower()))
        if invite is None:
            db.add(ProjectInvite(project_id=project.id, username=who.lower(), role=role,
                                 invited_by_id=by.id if by else None))
        else:
            invite.role = role
        return "invited"
    if user.id == project.owner_id:
        raise SharingError(f"{user.username} owns this project already.")
    grant = db.get(ProjectAccess, (user.id, project.id))
    if grant is None:
        db.add(ProjectAccess(user_id=user.id, project_id=project.id, role=role))
    else:
        grant.role = role
    return "granted"


def unshare(db: Session, project: Project, who: str) -> bool:
    """Remove a grant (by username/e-mail) or a pending invite. Returns whether anything was removed."""
    removed = False
    user = find_user(db, who)
    if user is not None:
        grant = db.get(ProjectAccess, (user.id, project.id))
        if grant is not None:
            db.delete(grant)
            removed = True
    for inv in project.invites:
        if inv.username == who.strip().lower():
            db.delete(inv)
            removed = True
    return removed


def claim_invites(db: Session, user: User) -> int:
    """Turn invites for this user's username/e-mail into grants (at login / creation)."""
    names = {user.username.lower()} | ({user.email.lower()} if user.email else set())
    invites = db.scalars(select(ProjectInvite).where(ProjectInvite.username.in_(names))).all()
    for inv in invites:
        project = inv.project
        if project.owner_id != user.id:
            grant = db.get(ProjectAccess, (user.id, project.id))
            if grant is None:
                db.add(ProjectAccess(user_id=user.id, project_id=project.id, role=inv.role))
            elif inv.role == "coowner":
                grant.role = "coowner"
        db.delete(inv)
    return len(invites)


def members(db: Session, project: Project) -> list[dict]:
    """Owner, grants and invites for the sharing card / API."""
    out = []
    if project.owner is not None:
        out.append({"username": project.owner.username, "email": project.owner.email, "role": "owner",
                    "pending": False, "user_id": project.owner.id})
    for g in sorted(project.grants, key=lambda g: g.user.username.lower()):
        out.append({"username": g.user.username, "email": g.user.email, "role": g.role,
                    "pending": False, "user_id": g.user_id})
    for inv in project.invites:
        out.append({"username": inv.username, "email": None, "role": inv.role, "pending": True,
                    "user_id": None})
    return out
