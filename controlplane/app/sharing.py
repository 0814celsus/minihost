"""Sharing projects with other users (viewer / co-owner), including people who
haven't logged in yet (stored as invites and claimed at their first login).

People from the public site (auth_source "extern", see app/site.py) are a
separate audience: they are addressed as "extern:<e-mail>", can only be viewers,
only of projects switched on for the internet, and only claim invites with a
verified e-mail address. An internal account with the same e-mail address is a
different person as far as sharing is concerned.
"""

from sqlalchemy import func, or_, select
from sqlalchemy.orm import Session

from app.models import Project, ProjectAccess, ProjectInvite, User
from app.site import EXTERN

ROLES = ("viewer", "coowner")
ROLE_LABELS = {"viewer": "Viewer", "coowner": "Co-owner", "owner": "Owner"}
INTERNAL_AUDIENCE = "internal"
EXTERN_PREFIX = EXTERN + ":"


class SharingError(ValueError):
    pass


def parse_who(who: str) -> tuple[str, str]:
    """'extern:Ann@x.org' -> ('extern', 'Ann@x.org'); 'bob' -> ('internal', 'bob')."""
    who = who.strip()
    if who.lower().startswith(EXTERN_PREFIX):
        return EXTERN, who[len(EXTERN_PREFIX):].strip()
    return INTERNAL_AUDIENCE, who


def address(audience: str, name: str) -> str:
    """Inverse of parse_who: how to refer to someone in forms and the API."""
    return EXTERN_PREFIX + name if audience == EXTERN else name


def _audience_filter(audience: str):
    return User.auth_source == EXTERN if audience == EXTERN else User.auth_source != EXTERN


def find_user(db: Session, who: str) -> User | None:
    audience, name = parse_who(who)
    name = name.lower()
    return db.scalar(select(User).where(_audience_filter(audience),
                                        or_(func.lower(User.username) == name, func.lower(User.email) == name)))


def share(db: Session, project: Project, who: str, role: str, by: User | None) -> str:
    """Grant `role` to a user (by username or e-mail, "extern:<e-mail>" for people
    from the internet). Returns 'granted' or 'invited'."""
    audience, name = parse_who(who)
    if role not in ROLES:
        raise SharingError("Choose viewer or co-owner.")
    if not name or len(name) > 255:
        raise SharingError("Enter a username or e-mail address.")
    if audience == EXTERN:
        if not project.internet:
            raise SharingError("People from the internet can only be added to projects that an admin "
                               "has made reachable from the internet.")
        if role != "viewer":
            raise SharingError("People from the internet can only be viewers.")
        if "@" not in name:
            raise SharingError("People from the internet are added by e-mail address.")
    user = find_user(db, who)
    if user is None:
        invite = db.scalar(select(ProjectInvite).where(ProjectInvite.project_id == project.id,
                                                       ProjectInvite.username == name.lower()))
        if invite is None:
            db.add(ProjectInvite(project_id=project.id, username=name.lower(), role=role, audience=audience,
                                 invited_by_id=by.id if by else None))
        else:
            invite.role, invite.audience = role, audience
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
    audience, name = parse_who(who)
    removed = False
    user = find_user(db, who)
    if user is not None:
        grant = db.get(ProjectAccess, (user.id, project.id))
        if grant is not None:
            db.delete(grant)
            removed = True
    for inv in project.invites:
        if inv.username == name.lower() and inv.audience == audience:
            db.delete(inv)
            removed = True
    return removed


def claim_invites(db: Session, user: User, email_verified: bool = False) -> int:
    """Turn invites for this user's username/e-mail into grants (at login / creation).

    Extern users only claim extern invites, and only with a verified e-mail;
    everyone else only claims internal invites.
    """
    if user.auth_source == EXTERN:
        if not (email_verified and user.email):
            return 0
        audience, names = EXTERN, {user.email.lower(), user.username.lower()}
    else:
        audience = INTERNAL_AUDIENCE
        names = {user.username.lower()} | ({user.email.lower()} if user.email else set())
    invites = db.scalars(select(ProjectInvite).where(ProjectInvite.username.in_(names),
                                                     ProjectInvite.audience == audience)).all()
    for inv in invites:
        project = inv.project
        if project.owner_id != user.id:
            grant = db.get(ProjectAccess, (user.id, project.id))
            role = "viewer" if audience == EXTERN else inv.role
            if grant is None:
                db.add(ProjectAccess(user_id=user.id, project_id=project.id, role=role))
            elif role == "coowner":
                grant.role = "coowner"
        db.delete(inv)
    return len(invites)


def members(db: Session, project: Project) -> list[dict]:
    """Owner, grants and invites for the sharing card / API. `who` is what to send
    back to change or remove the entry."""
    out = []
    if project.owner is not None:
        out.append({"username": project.owner.username, "email": project.owner.email, "role": "owner",
                    "pending": False, "user_id": project.owner.id, "extern": False,
                    "who": project.owner.username})
    for g in sorted(project.grants, key=lambda g: g.user.username.lower()):
        extern = g.user.auth_source == EXTERN
        out.append({"username": g.user.username, "email": g.user.email, "role": g.role,
                    "pending": False, "user_id": g.user_id, "extern": extern,
                    "who": address(EXTERN if extern else INTERNAL_AUDIENCE, g.user.username)})
    for inv in project.invites:
        out.append({"username": inv.username, "email": None, "role": inv.role, "pending": True,
                    "user_id": None, "extern": inv.audience == EXTERN,
                    "who": address(inv.audience, inv.username)})
    return out
