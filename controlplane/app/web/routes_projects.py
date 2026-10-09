"""Admin pages: projects, deployments, jobs, runs, secrets, access and app control."""

import secrets as pysecrets
from pathlib import Path

from fastapi import APIRouter, Depends, Form, HTTPException, Request
from fastapi.responses import PlainTextResponse, RedirectResponse
from sqlalchemy import select
from sqlalchemy.orm import Session

from app import logs
from app.auth.sessions import require_admin, verify_csrf
from app.config import get_settings
from app.crypto import encrypt
from app.db import get_db, session_scope
from app.models import Deployment, Job, Project, ProjectAccess, Run, Secret, User
from app.projects import deploy
from app.projects.manifest import ENV_KEY_RE, NAME_RE
from app import schedules
from app.runtime import apps, jobs, reports
from app.runtime.docker_client import find_containers
from app.web.sse import stream_log
from app.web.templating import render

router = APIRouter(dependencies=[Depends(require_admin), Depends(verify_csrf)])


def _project(db: Session, name: str) -> Project:
    p = db.scalar(select(Project).where(Project.name == name))
    if p is None:
        raise HTTPException(404, "No such project")
    return p


def _back(url: str) -> RedirectResponse:
    return RedirectResponse(url, status_code=303)


def _apply_settings(p: Project, *, description: str, git_url: str, branch: str, git_username: str,
                    git_token: str, ssh_key: str, visibility: str, poll_interval: str) -> None:
    if not git_url.strip():
        raise HTTPException(400, "Git URL is required")
    if visibility not in ("all_users", "restricted"):
        raise HTTPException(400, "Invalid visibility")
    p.description = description.strip()
    p.git_url = git_url.strip()
    p.branch = branch.strip() or "main"
    p.git_username = git_username.strip() or None
    p.visibility = visibility
    if git_token.strip():
        p.git_token_enc = encrypt(git_token.strip())
    if ssh_key.strip():
        p.ssh_key_enc = encrypt(ssh_key.strip())
    if poll_interval.strip():
        try:
            minutes = int(poll_interval)
        except ValueError:
            raise HTTPException(400, "Poll interval must be a whole number of minutes") from None
        if minutes < 1:
            raise HTTPException(400, "Poll interval must be at least 1 minute")
        p.poll_interval_minutes = minutes
    else:
        p.poll_interval_minutes = None


# ---- projects ---------------------------------------------------------------

@router.get("/projects/new")
def new_project_form(request: Request):
    return render(request, "project_new.html", error=None, form={})


@router.post("/projects")
def create_project(request: Request, name: str = Form(...), description: str = Form(""),
                   git_url: str = Form(...), branch: str = Form("main"), git_username: str = Form(""),
                   git_token: str = Form(""), ssh_key: str = Form(""),
                   visibility: str = Form("restricted"), poll_interval: str = Form(""),
                   deploy_now: bool = Form(False), db: Session = Depends(get_db, scope="function")):
    name = name.strip().lower()
    form = dict(name=name, description=description, git_url=git_url, branch=branch,
                git_username=git_username, visibility=visibility, poll_interval=poll_interval)
    error = None
    if not NAME_RE.match(name):
        error = "Name: lowercase letters, digits and dashes; must start with a letter or digit."
    elif db.scalar(select(Project).where(Project.name == name)):
        error = f"A project called {name} already exists."
    if error:
        return render(request, "project_new.html", status_code=400, error=error, form=form)
    p = Project(name=name, git_url="", webhook_secret=pysecrets.token_hex(20))
    try:
        _apply_settings(p, description=description, git_url=git_url, branch=branch,
                        git_username=git_username, git_token=git_token, ssh_key=ssh_key,
                        visibility=visibility, poll_interval=poll_interval)
    except HTTPException as e:
        return render(request, "project_new.html", status_code=400, error=e.detail, form=form)
    db.add(p)
    db.commit()
    if deploy_now:
        dep_id = deploy.start_deployment(p.id)
        return _back(f"/deployments/{dep_id}")
    return _back(f"/projects/{name}")


@router.get("/projects/{name}")
def project_page(request: Request, name: str, db: Session = Depends(get_db, scope="function")):
    p = _project(db, name)
    users = db.scalars(select(User).where(User.is_admin.is_(False)).order_by(User.username)).all()
    granted = {g.user_id for g in p.grants}
    job_rows = [{"job": j, "last": j.runs[0] if j.runs else None, "next": jobs.next_run_time(j.id)}
                for j in p.jobs if not j.is_report]
    report_rows = [report_row(p, j) for j in p.jobs if j.is_report]
    base = str(request.base_url).rstrip("/")
    try:
        state, error = apps.status(name) if p.app else ("none", None)
    except apps.AppNotAvailable:
        state, error = "none", None
    return render(request, "project.html", p=p, mf=p.manifest or {}, job_rows=job_rows,
                  state=state, error=error,
                  users=users, granted=granted, has_docs=reports.current_release(p.name) is not None,
                  report_rows=report_rows,
                  webhook_url=f"{base}/hooks/deploy/{p.name}",
                  data_dir=get_settings().data_dir / p.name,
                  deploying=any(d.status in deploy.ACTIVE_STATUSES for d in p.deployments))


def report_row(p: Project, j: Job) -> dict:
    """Everything the project and reports pages show about one report."""
    docs = (p.manifest or {}).get("docs", [])
    doc = j.doc
    spec = j.spec
    published = None
    if doc is not None:
        rel = reports.current_release_dir(p.name)
        sl = reports.slot(doc, docs)
        if rel is not None and (rel / sl / reports.entry_file(doc["path"])).exists():
            published = reports.latest_url(p.name, doc, docs)
    return {
        "job": j, "doc": doc, "path": j.doc_path, "missing": doc is None,
        "type": reports.TYPE_LABELS[reports.doc_type(j.doc_path)],
        "slug": reports.slug(j.doc_path),
        "last": j.runs[0] if j.runs else None,
        "schedule": schedules.describe(spec) if spec else None,
        "next": jobs.next_run_time(j.id),
        "latest_url": published,
        "versions": reports.versions(p.name, {"path": j.doc_path}),
    }


@router.get("/projects/{name}/partials/app")
def app_partial(request: Request, name: str, db: Session = Depends(get_db, scope="function")):
    p = _project(db, name)
    state, error = apps.status(name) if p.app else ("none", None)
    return render(request, "_app_status.html", p=p, state=state, error=error)


@router.post("/projects/{name}/settings")
def update_settings(name: str, description: str = Form(""), git_url: str = Form(...),
                    branch: str = Form("main"), git_username: str = Form(""), git_token: str = Form(""),
                    ssh_key: str = Form(""), clear_credentials: bool = Form(False),
                    visibility: str = Form("restricted"), poll_interval: str = Form(""),
                    db: Session = Depends(get_db, scope="function")):
    p = _project(db, name)
    if clear_credentials:
        p.git_token_enc = p.ssh_key_enc = None
    _apply_settings(p, description=description, git_url=git_url, branch=branch,
                    git_username=git_username, git_token=git_token, ssh_key=ssh_key,
                    visibility=visibility, poll_interval=poll_interval)
    return _back(f"/projects/{name}#settings")


@router.post("/projects/{name}/deploy")
def deploy_project(name: str, db: Session = Depends(get_db, scope="function")):
    p = _project(db, name)
    dep_id = deploy.start_deployment(p.id)
    if dep_id is None:
        dep_id = next(d.id for d in p.deployments if d.status in deploy.ACTIVE_STATUSES)
    return _back(f"/deployments/{dep_id}")


@router.post("/projects/{name}/webhook/rotate")
def rotate_webhook(name: str, db: Session = Depends(get_db, scope="function")):
    _project(db, name).webhook_secret = pysecrets.token_hex(20)
    return _back(f"/projects/{name}#deploy-triggers")


@router.post("/projects/{name}/delete")
def delete_project(name: str, confirm: str = Form(""), db: Session = Depends(get_db, scope="function")):
    p = _project(db, name)
    if confirm != name:
        raise HTTPException(400, "Type the project name to confirm deletion")
    db.rollback()
    deploy.delete_project(p.id)
    return _back("/")


# ---- secrets & access -------------------------------------------------------

@router.post("/projects/{name}/secrets")
def set_secret(name: str, key: str = Form(...), value: str = Form(...), db: Session = Depends(get_db, scope="function")):
    p = _project(db, name)
    key = key.strip()
    if not ENV_KEY_RE.match(key):
        raise HTTPException(400, "Secret names must be valid environment variable names")
    existing = next((s for s in p.secrets if s.key == key), None)
    if existing:
        existing.value_enc = encrypt(value)
    else:
        db.add(Secret(project=p, key=key, value_enc=encrypt(value)))
    return _back(f"/projects/{name}#secrets")


@router.post("/projects/{name}/secrets/{key}/delete")
def delete_secret(name: str, key: str, db: Session = Depends(get_db, scope="function")):
    p = _project(db, name)
    for s in p.secrets:
        if s.key == key:
            db.delete(s)
    return _back(f"/projects/{name}#secrets")


@router.post("/projects/{name}/access")
def grant(name: str, user_id: int = Form(...), db: Session = Depends(get_db, scope="function")):
    p = _project(db, name)
    if db.get(User, user_id) is None:
        raise HTTPException(404, "No such user")
    if db.get(ProjectAccess, (user_id, p.id)) is None:
        db.add(ProjectAccess(user_id=user_id, project_id=p.id))
    return _back(f"/projects/{name}#access")


@router.post("/projects/{name}/access/{user_id}/delete")
def revoke(name: str, user_id: int, db: Session = Depends(get_db, scope="function")):
    p = _project(db, name)
    g = db.get(ProjectAccess, (user_id, p.id))
    if g:
        db.delete(g)
    return _back(f"/projects/{name}#access")


# ---- app control ------------------------------------------------------------

@router.post("/projects/{name}/app/start")
def start_app(name: str, db: Session = Depends(get_db, scope="function")):
    _project(db, name)
    db.rollback()
    try:
        apps.ensure_running(name)
    except apps.AppNotAvailable:
        raise HTTPException(400, "This project has no deployed app") from None
    return _back(f"/projects/{name}#app")


@router.post("/projects/{name}/app/stop")
def stop_app(name: str, db: Session = Depends(get_db, scope="function")):
    _project(db, name)
    db.rollback()
    apps.stop(name, "stopped by admin")
    return _back(f"/projects/{name}#app")


@router.get("/projects/{name}/app/logs", response_class=PlainTextResponse)
def app_logs(name: str, db: Session = Depends(get_db, scope="function")):
    _project(db, name)
    running = find_containers("app", name, all=False)
    if running:
        return running[0].logs(tail=1000, timestamps=True).decode(errors="replace")
    saved = sorted((get_settings().logs_dir / "apps" / name).glob("*.log"), reverse=True)
    if saved:
        return f"(app is stopped; last saved log {saved[0].name})\n\n" + logs.tail(saved[0])
    return "(no logs yet)"


# ---- deployments ------------------------------------------------------------

@router.get("/deployments/{dep_id}")
def deployment_page(request: Request, dep_id: int, db: Session = Depends(get_db, scope="function")):
    d = db.get(Deployment, dep_id)
    if d is None:
        raise HTTPException(404, "No such deployment")
    return render(request, "deployment.html", d=d, p=d.project,
                  log_text=logs.tail(Path(d.log_path)) if d.finished else None)


@router.get("/deployments/{dep_id}/log")
def deployment_log_stream(dep_id: int):
    def finished() -> bool:
        with session_scope() as db:
            d = db.get(Deployment, dep_id)
            return d is None or d.finished
    return stream_log(logs.deployment_log(dep_id), finished)


@router.post("/deployments/{dep_id}/activate")
def activate_deployment(dep_id: int, db: Session = Depends(get_db, scope="function")):
    d = db.get(Deployment, dep_id)
    if d is None:
        raise HTTPException(404, "No such deployment")
    name = d.project.name
    db.rollback()
    try:
        deploy.rollback(dep_id)
    except ValueError as e:
        raise HTTPException(400, str(e)) from None
    return _back(f"/projects/{name}#deployments")


# ---- jobs & runs ------------------------------------------------------------

@router.get("/jobs/{job_id}")
def job_page(request: Request, job_id: int, db: Session = Depends(get_db, scope="function")):
    j = db.get(Job, job_id)
    if j is None:
        raise HTTPException(404, "No such job")
    return render(request, "job.html", j=j, p=j.project, next_run=jobs.next_run_time(j.id))


@router.post("/jobs/{job_id}/run")
def run_job(job_id: int, db: Session = Depends(get_db, scope="function")):
    j = db.get(Job, job_id)
    if j is None:
        raise HTTPException(404, "No such job")
    db.rollback()
    run_id = jobs.enqueue_run(job_id, "manual")
    if run_id is None:
        with session_scope() as s:
            active = s.scalar(select(Run.id).where(Run.job_id == job_id, Run.status.in_(jobs.ACTIVE_STATUSES)))
        if active is None:
            raise HTTPException(400, "The project has no active deployment")
        run_id = active
    return _back(f"/runs/{run_id}")


@router.post("/jobs/{job_id}/toggle")
def toggle_job(job_id: int, db: Session = Depends(get_db, scope="function")):
    j = db.get(Job, job_id)
    if j is None:
        raise HTTPException(404, "No such job")
    j.enabled = not j.enabled
    name = j.project.name
    db.commit()
    jobs.sync_schedules()
    return _back(f"/projects/{name}#jobs")


@router.get("/runs/{run_id}")
def run_page(request: Request, run_id: int, db: Session = Depends(get_db, scope="function")):
    r = db.get(Run, run_id)
    if r is None:
        raise HTTPException(404, "No such run")
    return render(request, "run.html", r=r, j=r.job, p=r.job.project,
                  log_text=logs.tail(Path(r.log_path)) if r.finished else None)


@router.get("/runs/{run_id}/log")
def run_log_stream(run_id: int):
    def finished() -> bool:
        with session_scope() as db:
            r = db.get(Run, run_id)
            return r is None or r.finished
    return stream_log(logs.run_log(run_id), finished)


@router.post("/runs/{run_id}/cancel")
def cancel_run(run_id: int):
    jobs.cancel(run_id)
    return _back(f"/runs/{run_id}")


# ---- calendar schedules (reports and jobs) ----------------------------------

def _schedulable_job(db: Session, job_id: int) -> Job:
    j = db.get(Job, job_id)
    if j is None:
        raise HTTPException(404, "No such job or report")
    return j


def _section(j: Job) -> str:
    return "reports" if j.is_report else "jobs"


def _default_spec() -> schedules.ScheduleSpec:
    from datetime import date
    return schedules.ScheduleSpec(frequency="daily", start=date.today().isoformat(), hour=6,
                                  timezone=get_settings().timezone)


def _schedule_page(request: Request, j: Job, spec: schedules.ScheduleSpec, error: str | None = None,
                   status_code: int = 200):
    preview = None
    if error is None:
        preview = {"describe": schedules.describe(spec), "warning": schedules.warning(spec),
                   "runs": schedules.next_runs(spec)}
    return render(request, "schedule.html", status_code=status_code, j=j, p=j.project, spec=spec,
                  error=error, preview=preview, timezones=schedules.timezones(),
                  weekday_names=schedules.WEEKDAY_NAMES, minutes=schedules.MINUTES,
                  doc_type=reports.TYPE_LABELS[reports.doc_type(j.doc_path)] if j.is_report else None,
                  section=_section(j))


def _spec_from_form(frequency, start, hour, minute, timezone, weekdays, month_day):
    return schedules.parse({"frequency": frequency, "start": start, "hour": hour, "minute": minute,
                            "timezone": timezone, "weekdays": weekdays, "month_day": month_day})


@router.get("/schedules/{job_id}")
def schedule_form(request: Request, job_id: int, db: Session = Depends(get_db, scope="function")):
    j = _schedulable_job(db, job_id)
    return _schedule_page(request, j, j.spec or _default_spec())


@router.post("/schedules/{job_id}")
def save_schedule(request: Request, job_id: int, frequency: str = Form(""), start: str = Form(""),
                  hour: str = Form(""), minute: str = Form("0"), timezone: str = Form("UTC"),
                  weekdays: list[str] = Form([]), month_day: str = Form(""),
                  db: Session = Depends(get_db, scope="function")):
    j = _schedulable_job(db, job_id)
    try:
        spec = _spec_from_form(frequency, start, hour, minute, timezone, weekdays, month_day)
    except ValueError as e:
        draft = _default_spec()
        return _schedule_page(request, j, j.spec or draft, error=str(e), status_code=400)
    j.schedule_spec = spec.to_json()
    j.enabled = True
    name, section = j.project.name, _section(j)
    db.commit()
    jobs.sync_schedules()
    return _back(f"/projects/{name}#{section}")


@router.post("/schedules/{job_id}/preview")
def preview_schedule(request: Request, job_id: int, frequency: str = Form(""), start: str = Form(""),
                     hour: str = Form(""), minute: str = Form("0"), timezone: str = Form("UTC"),
                     weekdays: list[str] = Form([]), month_day: str = Form(""),
                     db: Session = Depends(get_db, scope="function")):
    _schedulable_job(db, job_id)
    try:
        spec = _spec_from_form(frequency, start, hour, minute, timezone, weekdays, month_day)
    except ValueError as e:
        return render(request, "_schedule_preview.html", preview=None, error=str(e))
    return render(request, "_schedule_preview.html", error=None, preview={
        "describe": schedules.describe(spec), "warning": schedules.warning(spec),
        "runs": schedules.next_runs(spec)})


@router.post("/schedules/{job_id}/delete")
def delete_schedule(job_id: int, db: Session = Depends(get_db, scope="function")):
    j = _schedulable_job(db, job_id)
    name, section = j.project.name, _section(j)
    j.schedule_spec = None  # a job falls back to its cron line from platform.toml, if any
    if j.is_report and j.doc is None:  # report already gone from platform.toml
        db.delete(j)
    db.commit()
    jobs.sync_schedules()
    return _back(f"/projects/{name}#{section}")
