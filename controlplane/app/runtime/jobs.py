"""Scheduled and manual job runs, plus the background scheduler itself."""

import logging
import time
from datetime import UTC, datetime

from apscheduler.schedulers.background import BackgroundScheduler
from apscheduler.triggers.cron import CronTrigger
from docker.errors import NotFound
from docker.models.containers import Container
from sqlalchemy import select

from app import logs
from app.config import get_settings
from app.db import session_scope, utcnow
from app.models import Job, Project, Run
from app.notify import notify_failure
from app.projects.env import project_env
from app import schedules
from app.runtime import reports
from app.runtime.containers import RunResult, follow, start_container
from app.runtime.docker_client import (LABEL_RUN_ID, find_containers, labels,
                                       remove_container)
from app.runtime.workers import DaemonPool

log = logging.getLogger(__name__)

ACTIVE_STATUSES = ("queued", "running")

scheduler: BackgroundScheduler | None = None
_executor: DaemonPool | None = None
_scheduled: dict[str, str] = {}  # scheduler job id -> schedule signature it was added with


def _pool() -> DaemonPool:
    global _executor
    if _executor is None:
        _executor = DaemonPool(get_settings().max_concurrent_jobs, "job")
    return _executor


def start_scheduler(extra_jobs: list[tuple] = ()) -> None:
    """Start the scheduler. extra_jobs: (func, seconds, id) interval jobs."""
    global scheduler
    scheduler = BackgroundScheduler(timezone=get_settings().timezone)
    for func, seconds, job_id in extra_jobs:
        scheduler.add_job(func, "interval", seconds=seconds, id=job_id, coalesce=True,
                          max_instances=1)
    scheduler.start()
    sync_schedules()


def shutdown() -> None:
    if scheduler is not None:
        scheduler.shutdown(wait=False)


def sync_schedules() -> None:
    """Make the scheduler's cron jobs match enabled jobs of deployed projects."""
    if scheduler is None:
        return
    tz = get_settings().timezone
    wanted: dict[str, tuple[int, str]] = {}  # scheduler id -> (job id, schedule signature)
    with session_scope() as db:
        jobs = db.scalars(select(Job).join(Project).where(
            Job.enabled, Project.current_deployment_id.is_not(None))).all()
        for j in jobs:
            if j.is_report and j.doc is None:
                continue  # report removed from platform.toml: its schedule waits
            if j.schedule_spec:  # calendar schedule from the UI wins over the cron line
                wanted[f"job-{j.id}"] = (j.id, "spec:" + j.schedule_spec)
            elif not j.is_report and j.schedule:
                wanted[f"job-{j.id}"] = (j.id, "cron:" + j.schedule)
    for j in scheduler.get_jobs():
        if j.id.startswith("job-") and j.id not in wanted:
            j.remove()
            _scheduled.pop(j.id, None)
    for sid, (jid, sig) in wanted.items():
        if _scheduled.get(sid) == sig and scheduler.get_job(sid) is not None:
            continue  # unchanged: keep its next run time
        kind, value = sig.split(":", 1)
        trigger = (schedules.trigger(schedules.ScheduleSpec.from_json(value)) if kind == "spec"
                   else CronTrigger.from_crontab(value, timezone=tz))
        scheduler.add_job(enqueue_run, trigger, args=[jid, "schedule"], id=sid, replace_existing=True,
                          coalesce=True, max_instances=1, misfire_grace_time=600)
        _scheduled[sid] = sig


def next_run_time(job_id: int) -> datetime | None:
    if scheduler is None:
        return None
    j = scheduler.get_job(f"job-{job_id}")
    return j.next_run_time if j else None


def enqueue_run(job_id: int, trigger: str) -> int | None:
    """Queue a run unless one of the same job is already queued/running."""
    with session_scope() as db:
        job = db.get(Job, job_id)
        if job is None or job.project.current_deployment is None:
            return None
        busy = db.scalar(select(Run.id).where(Run.job_id == job_id, Run.status.in_(ACTIVE_STATUSES)))
        if busy is not None:
            log.info("job %s/%s: previous run %s still active, skipping", job.project.name, job.name, busy)
            return None
        run = Run(job_id=job_id, trigger=trigger, status="queued")
        db.add(run)
        db.flush()
        run.log_path = str(logs.run_log(run.id))
        logs.run_log(run.id).unlink(missing_ok=True)  # ids of deleted runs can be reused
        run_id = run.id
    _pool().submit(execute_run, run_id)
    return run_id


def execute_run(run_id: int, container: Container | None = None) -> None:
    s = get_settings()
    with session_scope() as db:
        run = db.get(Run, run_id)
        if run is None:
            return
        job, project = run.job, run.job.project
        deployment = project.current_deployment
        if deployment is None:
            run.status, run.error, run.finished_at = "failed", "project has no active deployment", utcnow()
            return
        ctx = dict(project=project.name, job=job.name, image=deployment.image_tag,
                   report=job.doc if job.is_report else None, doc_path=job.doc_path,
                   trigger=run.trigger,
                   command=job.command, timeout=job.timeout_seconds, memory=job.memory,
                   render_after=job.render_docs_after, sha=deployment.commit_sha or "",
                   docs=(deployment.manifest or {}).get("docs", []),
                   env=project_env(project, deployment.manifest))
        if container is None:
            run.status, run.started_at = "running", utcnow()
        started_at = run.started_at or utcnow()
        log_path = logs.run_log(run_id)

    error = None
    result = RunResult(exit_code=None, timed_out=False)
    if ctx["doc_path"] is not None:
        return _execute_report(run_id, ctx)
    try:
        if container is None:
            logs.append(log_path, f"[platform] {ctx['project']}/{ctx['job']} run #{run_id} "
                                  f"image {ctx['image']}\n[platform] $ {' '.join(ctx['command'])}")
            container = start_container(
                project=ctx["project"], image=ctx["image"], command=ctx["command"], env=ctx["env"],
                labels=labels(ctx["project"], "job", **{LABEL_RUN_ID: str(run_id)}),
                memory=ctx["memory"], cpus=s.job_cpus)
            with session_scope() as db:
                db.get(Run, run_id).container_id = container.id
            result = follow(container, log_path, time.time() + ctx["timeout"])
        else:
            logs.append(log_path, "[platform] re-attached after control-plane restart")
            deadline = started_at.replace(tzinfo=UTC).timestamp() + ctx["timeout"]
            result = follow(container, log_path, deadline, since=int(time.time()))
        status = "success" if result.ok else ("timed_out" if result.timed_out else "failed")
        logs.append(log_path, f"[platform] finished: {status} (exit code {result.exit_code})")
        if result.ok and ctx["render_after"] and ctx["docs"]:
            release = reports.render(project=ctx["project"], image=ctx["image"], docs=ctx["docs"],
                                     targets=ctx["docs"], release_id=f"{ctx['sha'][:12]}-r{run_id}",
                                     env=ctx["env"], log_path=log_path, trigger=f"job {ctx['job']}",
                                     commit=ctx["sha"], run_id=run_id)
            reports.publish(ctx["project"], release)
            reports.prune_releases(ctx["project"], s.keep_deployments)
            logs.append(log_path, "[platform] reports re-rendered and published")
    except Exception as e:  # noqa: BLE001 - record any failure on the run
        log.exception("run %s failed", run_id)
        status, error = "failed", str(e)
        logs.append(log_path, f"[platform] error: {e}")

    _finish(run_id, ctx, status, result.exit_code, error, log_path)


def _finish(run_id: int, ctx: dict, status: str, exit_code: int | None, error: str | None, log_path) -> None:
    with session_scope() as db:
        run = db.get(Run, run_id)
        run.status, run.exit_code, run.error = status, exit_code, error
        run.finished_at, run.container_id = utcnow(), None
        _prune_runs(db, run.job_id)
    if status != "success":
        what = f"report {ctx['project']}/{ctx['doc_path']}" if ctx["doc_path"] else f"job {ctx['project']}/{ctx['job']}"
        notify_failure(f"{what} {status}",
                       f"Run #{run_id} finished with status {status}.\n\n{logs.tail(log_path, 4000)}")


def _execute_report(run_id: int, ctx: dict) -> None:
    """Render one report on its own and publish it next to the others."""
    s = get_settings()
    log_path = logs.run_log(run_id)
    status, error = "success", None
    if ctx["report"] is None:
        status, error = "failed", f"{ctx['doc_path']} is not in the live version's platform.toml"
        logs.append(log_path, f"[platform] {error}")
        return _finish(run_id, ctx, status, None, error, log_path)

    def on_start(container):
        with session_scope() as db:
            db.get(Run, run_id).container_id = container.id

    logs.append(log_path, f"[platform] {ctx['project']}: rendering {ctx['doc_path']} (run #{run_id}, "
                          f"{ctx['trigger']}) with image {ctx['image']}")
    try:
        release = reports.render(
            project=ctx["project"], image=ctx["image"], docs=ctx["docs"], targets=[ctx["report"]],
            release_id=f"{ctx['sha'][:12]}-r{run_id}", env=ctx["env"], log_path=log_path,
            trigger=ctx["trigger"], commit=ctx["sha"], run_id=run_id,
            timeout_seconds=ctx["timeout"], on_start=on_start)
        reports.publish(ctx["project"], release)
        reports.prune_releases(ctx["project"], s.keep_deployments)
        logs.append(log_path, "[platform] published")
    except reports.RenderError as e:
        status, error = ("timed_out" if "timed out" in str(e) else "failed"), str(e)
        logs.append(log_path, f"[platform] {e}")
    except Exception as e:  # noqa: BLE001
        log.exception("report run %s failed", run_id)
        status, error = "failed", str(e)
        logs.append(log_path, f"[platform] error: {e}")
    _finish(run_id, ctx, status, None, error, log_path)


def _prune_runs(db, job_id: int) -> None:
    keep = get_settings().keep_runs_per_job
    old = db.scalars(select(Run).where(Run.job_id == job_id).order_by(Run.id.desc()).offset(keep)).all()
    for r in old:
        if r.status in ACTIVE_STATUSES:
            continue
        logs.run_log(r.id).unlink(missing_ok=True)
        db.delete(r)


def reconcile() -> None:
    """After a restart: re-attach to job containers still running, fail lost runs."""
    for c in find_containers("render"):
        remove_container(c)
    attached: set[int] = set()
    for c in find_containers("job"):
        try:
            run_id = int(c.labels.get(LABEL_RUN_ID, ""))
        except ValueError:
            remove_container(c)
            continue
        with session_scope() as db:
            run = db.get(Run, run_id)
            active = run is not None and run.status == "running"
        if not active:
            remove_container(c)
            continue
        attached.add(run_id)
        _pool().submit(execute_run, run_id, c)
    with session_scope() as db:
        for run in db.scalars(select(Run).where(Run.status.in_(ACTIVE_STATUSES))).all():
            if run.id not in attached:
                run.status, run.finished_at = "failed", utcnow()
                run.error = "interrupted by a control-plane restart"


def cancel(run_id: int) -> None:
    """Kill a running job container; the follower thread records the result."""
    with session_scope() as db:
        run = db.get(Run, run_id)
        cid = run.container_id if run else None
    if cid:
        from app.runtime.docker_client import client
        try:
            client().containers.get(cid).kill()
        except NotFound:
            pass
