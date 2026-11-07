"""Viewer-facing routes: the portal, the Shiny activator ("waking up" page),
app status API, and the deploy webhook."""

import hashlib
import hmac
import json

from fastapi import APIRouter, Depends, HTTPException, Request
from fastapi.responses import JSONResponse, RedirectResponse
from sqlalchemy import select
from sqlalchemy.orm import Session

from app.auth.access import can_create, can_manage, can_view, visible_projects
from app.auth.sessions import LoginRequired, current_user, require_user, verify_csrf
from app.db import get_db
from app.models import Project, User
from app.projects import deploy
from app.runtime import apps, reports
from app.site import INTERNAL, PUBLIC, site_of
from app.web.templating import render

router = APIRouter()


def _project_for_viewer(db: Session, user: User, name: str, site: str = INTERNAL) -> Project:
    p = db.scalar(select(Project).where(Project.name == name))
    if p is None or not can_view(db, user, p) or (site == PUBLIC and not p.internet):
        # same answer for "missing" and "forbidden" so names don't leak
        raise HTTPException(404, "No such project")
    return p


@router.get("/")
def portal(request: Request, user: User = Depends(require_user), db: Session = Depends(get_db, scope="function")):
    cards = []
    for p in visible_projects(db, user, site_of(request)):
        m = p.manifest or {}
        cards.append({
            "project": p,
            "has_app": bool(m.get("app")),
            "app_state": p.app.state if p.app else None,
            "has_docs": reports.current_release(p.name) is not None,
            "jobs": len([j for j in p.jobs if not j.is_report]),
            "manage": can_manage(db, user, p),
            "owner": p.owner.username if p.owner else None,
        })
    return render(request, "portal.html", cards=cards, can_create=can_create(user))


@router.get("/reports/{name}")
def reports_page(request: Request, name: str, user: User = Depends(require_user),
                 db: Session = Depends(get_db, scope="function")):
    """Viewer page: every report of a project, its schedule and previous versions."""
    from app.web.routes_projects import report_row
    p = _project_for_viewer(db, user, name, site_of(request))
    manage = can_manage(db, user, p)
    rows = [report_row(p, j) for j in p.jobs if j.is_report and not (j.doc is None and not manage)]
    return render(request, "reports.html", p=p, rows=rows, manage=manage)


@router.get("/apps/{name}")
def app_no_slash(name: str):
    return RedirectResponse(f"/apps/{name}/", status_code=301)


@router.api_route("/apps/{name}/{path:path}", methods=["GET", "HEAD", "POST", "PUT", "DELETE"])
def activator(request: Request, name: str, path: str, user: User | None = Depends(current_user),
              db: Session = Depends(get_db, scope="function")):
    """Reached only while Traefik has no healthy route to the app container."""
    if user is None:
        raise LoginRequired(request.url.path)
    p = _project_for_viewer(db, user, name, site_of(request))
    if request.method != "GET" or request.headers.get("upgrade", "").lower() == "websocket":
        return JSONResponse({"state": "stopped"}, status_code=503)
    try:
        # a failed app is only retried via the "Try again" button, not on every page load
        if p.app is not None and p.app.state != "failed":
            apps.ensure_running(name)
        state, error = apps.status(name)
    except apps.AppNotAvailable:
        return render(request, "message.html", status_code=404, title="No app here",
                      message=f"{name} does not have a deployed app.")
    return render(request, "wake.html", status_code=503, project=p, state=state,
                  error=error if can_manage(db, user, p) else None, manage=can_manage(db, user, p))


@router.get("/api/apps/{name}/status")
def app_status(request: Request, name: str, user: User = Depends(require_user),
               db: Session = Depends(get_db, scope="function")):
    p = _project_for_viewer(db, user, name, site_of(request))
    try:
        state, error = apps.status(name)
    except apps.AppNotAvailable:
        raise HTTPException(404, "No app") from None
    return {"state": state, "error": error if can_manage(db, user, p) else None}


@router.post("/api/apps/{name}/start", dependencies=[Depends(verify_csrf)])
def app_start(request: Request, name: str, user: User = Depends(require_user),
              db: Session = Depends(get_db, scope="function")):
    _project_for_viewer(db, user, name, site_of(request))
    try:
        return {"state": apps.ensure_running(name)}
    except apps.AppNotAvailable:
        raise HTTPException(404, "No app") from None


@router.post("/api/apps/{name}/stop", dependencies=[Depends(verify_csrf)])
def app_stop(name: str, user: User = Depends(require_user), db: Session = Depends(get_db, scope="function")):
    p = _project_for_viewer(db, user, name)
    if not can_manage(db, user, p):
        raise HTTPException(403, "Only the project's owners and admins can stop the app")
    db.rollback()
    apps.stop(name, f"stopped by {user.username}")
    return {"state": "stopped"}


def _valid_webhook(request: Request, body: bytes, secret: str) -> bool:
    def sig_ok(header: str, prefix: str = "") -> bool:
        supplied = request.headers.get(header, "")
        expected = prefix + hmac.new(secret.encode(), body, hashlib.sha256).hexdigest()
        return bool(supplied) and hmac.compare_digest(supplied, expected)

    for token_header in ("x-platform-token", "x-gitlab-token"):
        supplied = request.headers.get(token_header)
        if supplied:
            return hmac.compare_digest(supplied, secret)
    return sig_ok("x-hub-signature-256", "sha256=") or sig_ok("x-gitea-signature")


@router.post("/hooks/deploy/{name}")
async def webhook(name: str, request: Request, db: Session = Depends(get_db, scope="function")):
    """Git push webhook (GitHub/Gitea/GitLab style, or X-Platform-Token)."""
    p = db.scalar(select(Project).where(Project.name == name))
    body = await request.body()
    if p is None or not _valid_webhook(request, body, p.webhook_secret):
        raise HTTPException(403, "Invalid webhook signature")
    try:
        ref = json.loads(body).get("ref") if body else None
    except (ValueError, AttributeError):
        ref = None
    if ref and ref != f"refs/heads/{p.branch}":
        return {"status": "ignored", "reason": f"push to {ref}, deploying {p.branch}"}
    dep_id = deploy.start_deployment(p.id, trigger="webhook")
    return {"status": "queued" if dep_id else "busy", "deployment": dep_id}
