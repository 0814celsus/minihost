"""Who may see which project, and the forwardAuth decision for /apps and /docs."""

import re
from dataclasses import dataclass

from sqlalchemy import select
from sqlalchemy.orm import Session

from app.auth.sessions import login_redirect_url
from app.config import get_settings
from app.models import Project, ProjectAccess, User
from app.site import EXTERN, INTERNAL, PUBLIC

_CONTENT_PATH_RE = re.compile(r"^/(apps|docs)/([^/?#]+)")
# Path tricks that could make the checked project differ from the served one.
_SUSPICIOUS_RE = re.compile(r"(^|/)\.\.?(/|$|\?)|%2e|%2f|%5c|\\", re.IGNORECASE)


def project_role(db: Session, user: User | None, project: Project) -> str | None:
    """'admin' | 'owner' | 'coowner' | 'viewer' | None (no access).

    People from the public site are at most viewers, need an explicit share and
    a project that is switched on for the internet.
    """
    if user is None:
        return None
    if user.auth_source == EXTERN:
        if not project.internet:
            return None
        return "viewer" if db.get(ProjectAccess, (user.id, project.id)) is not None else None
    if user.is_admin:
        return "admin"
    if project.owner_id == user.id:
        return "owner"
    grant = db.get(ProjectAccess, (user.id, project.id))
    if grant is not None:
        return grant.role
    return "viewer" if project.visibility == "all_users" else None


def can_view(db: Session, user: User | None, project: Project) -> bool:
    return project_role(db, user, project) is not None


def can_manage(db: Session, user: User | None, project: Project) -> bool:
    """Run jobs, edit schedules/secrets, start/stop the app, share."""
    return project_role(db, user, project) in ("admin", "owner", "coowner")


def can_deploy(db: Session, user: User | None, project: Project) -> bool:
    """Deploy, roll back and change where the code comes from: publishers only."""
    role = project_role(db, user, project)
    return role == "admin" or (role in ("owner", "coowner") and bool(user and user.is_publisher))


def can_delete(db: Session, user: User | None, project: Project) -> bool:
    role = project_role(db, user, project)
    return role == "admin" or (role == "owner" and bool(user and user.is_publisher))


def can_create(user: User | None) -> bool:
    return bool(user and (user.is_admin or user.is_publisher))


def visible_projects(db: Session, user: User, site: str = INTERNAL) -> list[Project]:
    projects = db.scalars(select(Project).order_by(Project.name)).all()
    return [p for p in projects if can_view(db, user, p) and (site != PUBLIC or p.internet)]


def parse_content_path(uri: str) -> tuple[str, str] | None:
    """'/apps/sales/foo?x=1' -> ('apps', 'sales'); anything else -> None."""
    if _SUSPICIOUS_RE.search(uri.split("?", 1)[0]):
        return None
    m = _CONTENT_PATH_RE.match(uri)
    return (m.group(1), m.group(2)) if m else None


@dataclass
class Decision:
    status: int
    location: str | None = None
    user: str | None = None
    email: str | None = None
    kind: str | None = None
    project: str | None = None
    # the app asked for the viewer's access token (and the server allows it)
    forward_token: bool = False


def decide(db: Session, user: User | None, uri: str, wants_html: bool, site: str = INTERNAL) -> Decision:
    """Decide whether a request for `uri` (from X-Forwarded-Uri) may pass.

    Unknown paths are denied, so a misconfigured route can never become public.
    On the public site the project must also be switched on for the internet.
    """
    parsed = parse_content_path(uri)
    if parsed is None:
        return Decision(403)
    kind, name = parsed
    if user is None:
        if wants_html:
            return Decision(302, location=login_redirect_url(uri))
        return Decision(401)
    project = db.scalar(select(Project).where(Project.name == name))
    if project is None:
        return Decision(404 if user.is_admin else 403)
    if not can_view(db, user, project) or (site == PUBLIC and not project.internet):
        return Decision(403)
    app = (project.manifest or {}).get("app") or {}
    forward = (kind == "apps" and get_settings().forward_access_tokens
               and app.get("forward_access_token") is True)
    return Decision(200, user=user.username, email=user.email or "", kind=kind, project=name,
                    forward_token=forward)
