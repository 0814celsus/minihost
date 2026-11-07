"""JSON API for scripts and Claude Code (bearer-token auth).

Same rules as the web UI: admins manage everything, owners/co-owners their
projects; creating projects and deploying need the publisher (or admin) role.

    GET    /api/v1/me
    POST   /api/v1/validate                          body: platform.toml text
    GET    /api/v1/projects
    POST   /api/v1/projects                          {name, git_url, branch?, visibility?, description?}
    GET    /api/v1/projects/{name}
    PATCH  /api/v1/projects/{name}                   {git_url?, branch?, visibility?, description?, poll_interval_minutes?}
    POST   /api/v1/projects/{name}/deploy
    GET    /api/v1/projects/{name}/app               {state, error}
    POST   /api/v1/projects/{name}/app/start         wake the app (state: starting/running)
    POST   /api/v1/projects/{name}/app/stop
    GET    /api/v1/projects/{name}/app/logs          text
    GET    /api/v1/deployments/{id}
    GET    /api/v1/deployments/{id}/log?offset=N     text; headers X-Log-Offset, X-Finished
    POST   /api/v1/jobs/{id}/run
    GET    /api/v1/runs/{id}
    GET    /api/v1/runs/{id}/log?offset=N
    PUT    /api/v1/projects/{name}/secrets/{key}     {value}
    DELETE /api/v1/projects/{name}/secrets/{key}
    GET    /api/v1/projects/{name}/sharing           owner, co-owners, viewers, pending invites
    PUT    /api/v1/projects/{name}/access/{who}      {role: viewer|coowner}; unknown people are invited;
                                                      who = extern:<e-mail> for people from the internet
    DELETE /api/v1/projects/{name}/access/{who}
    PUT    /api/v1/jobs/{job_id}/schedule            {frequency, start, hour, minute?, timezone?, weekdays?, month_day?}
    DELETE /api/v1/jobs/{job_id}/schedule            a job falls back to its platform.toml cron
           (/api/v1/reports/{job_id}/schedule is the same; job ids of reports are listed per project)
"""

import secrets as pysecrets
import tomllib
from pathlib import Path

from fastapi import APIRouter, Body, Depends, HTTPException, Request
from fastapi.responses import JSONResponse, PlainTextResponse
from sqlalchemy import select
from sqlalchemy.orm import Session

from app import logs, schedules, sharing
from app.auth import access
from app.auth.tokens import api_user
from app.config import get_settings
from app.crypto import encrypt
from app.db import get_db
from app.models import Deployment, Job, Project, ProjectAccess, Run, Secret, User
from app.projects import deploy
from app.projects.manifest import ENV_KEY_RE, NAME_RE, ManifestError, validate
from app.runtime import apps, jobs, reports
from app.web.routes_auth import public_base
from app.web.routes_projects import _apply_settings, _require, read_app_logs, report_row

router = APIRouter(prefix="/api/v1")
DB = Depends(get_db, scope="function")
USER = Depends(api_user)


def _ts(dt):
    return dt.isoformat() + "Z" if dt else None


def _deployment(request: Request, d: Deployment | None) -> dict | None:
    if d is None:
        return None
    base = public_base(request)
    return {"id": d.id, "project": d.project.name, "status": d.status, "trigger": d.trigger,
            "finished": d.finished, "commit": d.commit_sha, "message": d.commit_message,
            "image": d.image_tag, "error": d.error, "created_at": _ts(d.created_at),
            "finished_at": _ts(d.finished_at), "page": f"{base}/deployments/{d.id}",
            "log": f"{base}/api/v1/deployments/{d.id}/log"}


def _run(request: Request, r: Run) -> dict:
    base = public_base(request)
    j = r.job
    return {"id": r.id, "job_id": j.id, "job": j.doc_path if j.is_report else j.name,
            "kind": j.kind, "status": r.status, "finished": r.finished, "trigger": r.trigger,
            "exit_code": r.exit_code, "error": r.error, "created_at": _ts(r.created_at),
            "started_at": _ts(r.started_at), "finished_at": _ts(r.finished_at),
            "page": f"{base}/runs/{r.id}", "log": f"{base}/api/v1/runs/{r.id}/log"}


def _project(request: Request, db: Session, p: Project, full: bool = True) -> dict:
    base = public_base(request)
    m = p.manifest or {}
    out = {
        "name": p.name, "description": p.description, "git_url": p.git_url, "branch": p.branch,
        "visibility": p.visibility, "poll_interval_minutes": p.poll_interval_minutes,
        "live": _deployment(request, p.current_deployment),
        "deploying": _deployment(request, next((d for d in p.deployments
                                                 if d.status in deploy.ACTIVE_STATUSES), None)),
        "urls": {
            "manage": f"{base}/projects/{p.name}",
            "app": f"{base}/apps/{p.name}/" if m.get("app") else None,
            "docs": f"{base}/docs/{p.name}/" if reports.current_release(p.name) else None,
            "reports": f"{base}/reports/{p.name}" if m.get("docs") else None,
        },
    }
    if not full:
        return out
    try:
        app_state = apps.status(p.name)[0] if p.app else None
    except apps.AppNotAvailable:
        app_state = None
    out.update({
        "manifest": m or None,
        "app": {"state": app_state} if m.get("app") else None,
        "jobs": [{"id": j.id, "name": j.name, "schedule": j.schedule,
                  "calendar_schedule": schedules.describe(j.spec) if j.spec else None,
                  "schedule_source": "ui" if j.spec else ("platform.toml" if j.schedule else None),
                  "enabled": j.enabled,
                  "next_run": _ts_aware(jobs.next_run_time(j.id)),
                  "last_run": _run(request, j.runs[0]) if j.runs else None}
                 for j in p.jobs if not j.is_report],
        "reports": [{"job_id": r["job"].id, "path": r["path"], "type": r["type"],
                     "in_live_version": not r["missing"], "schedule": r["schedule"],
                     "schedule_enabled": r["job"].enabled, "next_run": _ts_aware(r["next"]),
                     "latest_url": base + r["latest_url"] if r["latest_url"] else None,
                     "versions": len(r["versions"]),
                     "last_run": _run(request, r["last"]) if r["last"] else None}
                    for r in (report_row(p, j) for j in p.jobs if j.is_report)],
        "secrets": [s.key for s in p.secrets],
        "owner": p.owner.username if p.owner else None,
        "role": None,  # filled in by the caller
        "members": sharing.members(db, p),
        "webhook": {"url": f"{base}/hooks/deploy/{p.name}", "header": "X-Platform-Token"},
    })
    return out


def _ts_aware(dt):
    return dt.isoformat() if dt else None


def _get_project(db: Session, user: User, name: str, need: str = "manage") -> Project:
    p = db.scalar(select(Project).where(Project.name == name))
    if p is None or not access.can_view(db, user, p):
        raise HTTPException(404, f"No project called {name!r}")
    return _require(db, user, p, need)


def _owned(db: Session, user: User, obj, what: str):
    """A deployment/job/run of a project the caller may manage (404 otherwise)."""
    if obj is None:
        raise HTTPException(404, f"No such {what}")
    project = obj.project if hasattr(obj, "project") else obj.job.project
    if not access.can_view(db, user, project):
        raise HTTPException(404, f"No such {what}")
    _require(db, user, project)
    return obj


def _require_creator(user: User) -> None:
    if not access.can_create(user):
        raise HTTPException(403, "Creating projects needs the admin or publisher role")


def _log_response(path: Path, offset: int, finished: bool) -> PlainTextResponse:
    data = b""
    if path.is_file():
        with open(path, "rb") as f:
            f.seek(max(offset, 0))
            data = f.read(2_000_000)
    return PlainTextResponse(data.decode(errors="replace"), headers={
        "X-Log-Offset": str(max(offset, 0) + len(data)), "X-Finished": "true" if finished else "false"})


@router.get("/me")
def me(user: User = Depends(api_user)):
    return {"username": user.username, "is_admin": user.is_admin, "is_publisher": user.is_publisher,
            "can_create_projects": access.can_create(user), "auth_source": user.auth_source,
            "timezone": get_settings().timezone}


@router.post("/validate")
async def validate_manifest(request: Request, user: User = USER):
    """Validate platform.toml text (request body). File paths are checked at deploy time."""
    _require_creator(user)
    try:
        m = validate(tomllib.loads((await request.body()).decode()))
    except (tomllib.TOMLDecodeError, UnicodeDecodeError) as e:
        return JSONResponse({"ok": False, "error": f"platform.toml is not valid TOML: {e}"}, status_code=422)
    except ManifestError as e:
        return JSONResponse({"ok": False, "error": str(e)}, status_code=422)
    return {"ok": True, "manifest": m}


@router.get("/projects")
def list_projects(request: Request, db: Session = DB, user: User = USER):
    """Projects the caller can manage (owner, co-owner, or all for admins)."""
    return [{**_project(request, db, p, full=False), "role": access.project_role(db, user, p)}
            for p in db.scalars(select(Project).order_by(Project.name)).all()
            if access.can_manage(db, user, p)]


@router.post("/projects", status_code=201)
def create_project(request: Request, body: dict = Body(...), db: Session = DB, user: User = USER):
    _require_creator(user)
    name = str(body.get("name", "")).strip().lower()
    if not NAME_RE.match(name):
        raise HTTPException(400, "name: lowercase letters, digits and dashes; must start with a letter or digit")
    if db.scalar(select(Project).where(Project.name == name)):
        raise HTTPException(409, f"A project called {name} already exists")
    p = Project(name=name, git_url="", webhook_secret=pysecrets.token_hex(20), owner_id=user.id)
    _apply_settings(p, description=str(body.get("description", "")), git_url=str(body.get("git_url", "")),
                    branch=str(body.get("branch", "main")), git_username="", git_token="", ssh_key="",
                    visibility=str(body.get("visibility", "restricted")),
                    poll_interval=str(body.get("poll_interval_minutes") or ""))
    db.add(p)
    db.flush()
    return _project(request, db, p)


@router.get("/projects/{name}")
def get_project(request: Request, name: str, db: Session = DB, user: User = USER):
    p = _get_project(db, user, name)
    return {**_project(request, db, p), "role": access.project_role(db, user, p),
            "can_deploy": access.can_deploy(db, user, p)}


@router.patch("/projects/{name}")
def update_project(request: Request, name: str, body: dict = Body(...), db: Session = DB, user: User = USER):
    code_fields = {"git_url", "branch", "poll_interval_minutes"}
    p = _get_project(db, user, name, "deploy" if code_fields & set(body) else "manage")
    poll = body.get("poll_interval_minutes", p.poll_interval_minutes)
    _apply_settings(p, description=str(body.get("description", p.description)),
                    git_url=str(body.get("git_url", p.git_url)), branch=str(body.get("branch", p.branch)),
                    git_username=p.git_username or "", git_token="", ssh_key="",
                    visibility=str(body.get("visibility", p.visibility)),
                    poll_interval=str(poll) if poll else "")
    return _project(request, db, p)


@router.post("/projects/{name}/deploy", status_code=202)
def deploy_project(request: Request, name: str, db: Session = DB, user: User = USER):
    p = _get_project(db, user, name, "deploy")
    project_id = p.id
    db.rollback()
    dep_id = deploy.start_deployment(project_id, trigger="api")
    already = dep_id is None
    if already:
        dep_id = db.scalar(select(Deployment.id).where(Deployment.project_id == project_id,
                                                       Deployment.status.in_(deploy.ACTIVE_STATUSES)))
    return {"already_running": already, "deployment": _deployment(request, db.get(Deployment, dep_id))}


def _app_project(db: Session, user: User, name: str) -> str:
    p = _get_project(db, user, name)
    if p.app is None:
        raise HTTPException(404, f"{name} has no deployed app")
    return p.name


@router.get("/projects/{name}/app")
def app_status(name: str, db: Session = DB, user: User = USER):
    _app_project(db, user, name)
    state, error = apps.status(name)
    return {"state": state, "error": error}


@router.post("/projects/{name}/app/start")
def app_start(name: str, db: Session = DB, user: User = USER):
    _app_project(db, user, name)
    db.rollback()
    return {"state": apps.ensure_running(name)}


@router.post("/projects/{name}/app/stop")
def app_stop(name: str, db: Session = DB, user: User = USER):
    _app_project(db, user, name)
    db.rollback()
    apps.stop(name, "stopped via API")
    return {"state": "stopped"}


@router.get("/projects/{name}/app/logs", response_class=PlainTextResponse)
def app_logs(name: str, db: Session = DB, user: User = USER):
    _app_project(db, user, name)
    return read_app_logs(name)


@router.get("/deployments/{dep_id}")
def get_deployment(request: Request, dep_id: int, db: Session = DB, user: User = USER):
    d = _owned(db, user, db.get(Deployment, dep_id), "deployment")
    return _deployment(request, d)


@router.get("/deployments/{dep_id}/log")
def deployment_log(dep_id: int, offset: int = 0, db: Session = DB, user: User = USER):
    d = _owned(db, user, db.get(Deployment, dep_id), "deployment")
    return _log_response(logs.deployment_log(dep_id), offset, d.finished)


@router.post("/jobs/{job_id}/run", status_code=202)
def run_job(request: Request, job_id: int, db: Session = DB, user: User = USER):
    _owned(db, user, db.get(Job, job_id), "job or report")
    db.rollback()
    run_id = jobs.enqueue_run(job_id, "api")
    if run_id is None:
        run_id = db.scalar(select(Run.id).where(Run.job_id == job_id, Run.status.in_(jobs.ACTIVE_STATUSES)))
        if run_id is None:
            raise HTTPException(409, "The project has no live deployment")
    return _run(request, db.get(Run, run_id))


@router.get("/runs/{run_id}")
def get_run(request: Request, run_id: int, db: Session = DB, user: User = USER):
    r = _owned(db, user, db.get(Run, run_id), "run")
    return _run(request, r)


@router.get("/runs/{run_id}/log")
def run_log(run_id: int, offset: int = 0, db: Session = DB, user: User = USER):
    r = _owned(db, user, db.get(Run, run_id), "run")
    return _log_response(logs.run_log(run_id), offset, r.finished)


@router.put("/projects/{name}/secrets/{key}")
def set_secret(name: str, key: str, body: dict = Body(...), db: Session = DB, user: User = USER):
    p = _get_project(db, user, name)
    if not ENV_KEY_RE.match(key):
        raise HTTPException(400, "Secret names must be valid environment variable names")
    value = body.get("value")
    if not isinstance(value, str):
        raise HTTPException(400, 'Send {"value": "..."}')
    existing = next((s for s in p.secrets if s.key == key), None)
    if existing:
        existing.value_enc = encrypt(value)
    else:
        db.add(Secret(project=p, key=key, value_enc=encrypt(value)))
    return {"ok": True, "key": key, "note": "applies to new job runs, renders and app starts"}


@router.delete("/projects/{name}/secrets/{key}")
def delete_secret(name: str, key: str, db: Session = DB, user: User = USER):
    p = _get_project(db, user, name)
    for s in p.secrets:
        if s.key == key:
            db.delete(s)
    return {"ok": True}


@router.get("/projects/{name}/sharing")
def get_sharing(name: str, db: Session = DB, user: User = USER):
    p = _get_project(db, user, name)
    return {"visibility": p.visibility, "internet": p.internet, "members": sharing.members(db, p)}


@router.put("/projects/{name}/access/{who}")
def grant(name: str, who: str, body: dict | None = Body(None), db: Session = DB, user: User = USER):
    """Share with a user (username or e-mail) as viewer or co-owner. Unknown people get an
    invite that turns into access at their first login."""
    p = _get_project(db, user, name)
    try:
        result = sharing.share(db, p, who, str((body or {}).get("role", "viewer")), user)
    except sharing.SharingError as e:
        raise HTTPException(400, str(e)) from None
    return {"ok": True, "result": result}


@router.delete("/projects/{name}/access/{who}")
def revoke(name: str, who: str, db: Session = DB, user: User = USER):
    p = _get_project(db, user, name)
    return {"ok": True, "removed": sharing.unshare(db, p, who)}


@router.put("/jobs/{job_id}/schedule")
@router.put("/reports/{job_id}/schedule")
def set_schedule(job_id: int, body: dict = Body(...), db: Session = DB, user: User = USER):
    j = _owned(db, user, db.get(Job, job_id), "job or report")
    form = {k: (v if isinstance(v, list) else str(v)) for k, v in body.items()}
    form.setdefault("timezone", get_settings().timezone)
    try:
        spec = schedules.parse(form)
    except ValueError as e:
        raise HTTPException(400, str(e)) from None
    j.schedule_spec = spec.to_json()
    j.enabled = True
    db.commit()
    jobs.sync_schedules()
    return {"ok": True, "schedule": schedules.describe(spec), "warning": schedules.warning(spec),
            "next_runs": [r.isoformat() for r in schedules.next_runs(spec)]}


@router.delete("/jobs/{job_id}/schedule")
@router.delete("/reports/{job_id}/schedule")
def delete_schedule(job_id: int, db: Session = DB, user: User = USER):
    j = _owned(db, user, db.get(Job, job_id), "job or report")
    j.schedule_spec = None
    fallback = None if j.is_report else j.schedule
    db.commit()
    jobs.sync_schedules()
    return {"ok": True, "now": f"platform.toml cron {fallback}" if fallback else "not scheduled"}
