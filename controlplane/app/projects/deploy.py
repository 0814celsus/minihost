"""Deployment pipeline: clone -> validate manifest -> build image -> render docs -> activate.

A deployment only becomes the project's current one if every step succeeds, so a
broken commit never replaces a working version. Rollback re-activates an older
successful deployment whose image still exists.
"""

import json
import logging
import shutil
import threading
import traceback
from collections import defaultdict
from datetime import timedelta

from docker.errors import APIError, ImageNotFound
from sqlalchemy import select

from app import logs
from app.config import get_settings
from app.durations import parse_duration
from app.db import session_scope, utcnow
from app.models import App, Deployment, Job, Project
from app.notify import notify_failure
from app.projects import builder, git
from app.projects import manifest as manifest_mod
from app.projects.env import project_env
from app.runtime import apps, jobs, reports
from app.runtime.docker_client import client, find_containers, image_exists, remove_container
from app.runtime.workers import DaemonPool

log = logging.getLogger(__name__)

ACTIVE_STATUSES = ("pending", "building", "rendering")
EXPECTED_ERRORS = (git.GitError, manifest_mod.ManifestError, builder.BuildError, reports.RenderError)

_pool: DaemonPool | None = None
_project_locks: defaultdict[int, threading.Lock] = defaultdict(threading.Lock)


def _executor() -> DaemonPool:
    global _pool
    if _pool is None:
        _pool = DaemonPool(get_settings().max_concurrent_builds, "deploy")
    return _pool


def release_id(d: Deployment) -> str:
    return f"{(d.commit_sha or 'unknown')[:12]}-d{d.id}"


def start_deployment(project_id: int, trigger: str = "manual") -> int | None:
    """Queue a build of the branch head. Returns None if one is already in progress."""
    with session_scope() as db:
        busy = db.scalar(select(Deployment.id).where(
            Deployment.project_id == project_id, Deployment.status.in_(ACTIVE_STATUSES)))
        if busy is not None:
            return None
        d = Deployment(project_id=project_id, trigger=trigger, status="pending")
        db.add(d)
        db.flush()
        d.log_path = str(logs.deployment_log(d.id))
        # SQLite can reuse the id of a deleted deployment: never append to its old log
        logs.deployment_log(d.id).unlink(missing_ok=True)
        dep_id = d.id
    _executor().submit(_run_deployment, dep_id)
    return dep_id


def _set(dep_id: int, **fields) -> None:
    with session_scope() as db:
        d = db.get(Deployment, dep_id)
        for k, v in fields.items():
            setattr(d, k, v)


def _run_deployment(dep_id: int) -> None:
    s = get_settings()
    log_path = logs.deployment_log(dep_id)
    with session_scope() as db:
        d = db.get(Deployment, dep_id)
        project = d.project
        project_id, name = project.id, project.name
        db.expunge(project)
    workdir = s.builds_dir / str(dep_id)
    with _project_locks[project_id]:
        try:
            _set(dep_id, status="building")
            src = workdir / "src"
            workdir.mkdir(parents=True, exist_ok=True)
            logs.append(log_path, f"[miniHost] cloning {project.git_url} ({project.branch})")
            sha, subject = git.clone(project, src)
            logs.append(log_path, f"[miniHost] commit {sha[:12]}: {subject}")
            m = manifest_mod.load(src)
            logs.append(log_path, "[miniHost] platform.toml:\n" + json.dumps(m, indent=2))
            if m["app"] and m["app"]["forward_access_token"] and not s.forward_access_tokens:
                logs.append(log_path, "[miniHost] note: [app] forward_access_token is set, but this "
                            "server doesn't keep access tokens (PLATFORM_FORWARD_ACCESS_TOKENS), "
                            "so the app gets an empty X-Platform-Access-Token header")
            tag = builder.image_tag(name, sha, dep_id)
            _set(dep_id, commit_sha=sha, commit_message=subject, manifest_json=json.dumps(m),
                 image_tag=tag)
            dockerfile = builder.prepare(m["runtime"], src)
            logs.append(log_path, f"[miniHost] building image {tag} from {dockerfile}")
            builder.build(name, src, dockerfile, tag, log_path)

            release = None
            targets = [d for d in m["docs"] if d["render_on_deploy"]]
            if targets:
                _set(dep_id, status="rendering")
                with session_scope() as db:
                    env = project_env(db.get(Project, project_id), m)
                    rid = release_id(db.get(Deployment, dep_id))
                logs.append(log_path, "[miniHost] rendering reports")
                release = reports.render(project=name, image=tag, docs=m["docs"], targets=targets,
                                         release_id=rid, env=env, log_path=log_path,
                                         trigger="deploy", commit=sha)
            activate(dep_id, release_dir=release)
            _set(dep_id, status="success", finished_at=utcnow())
            logs.append(log_path, "[miniHost] deployment succeeded and is now live")
        except Exception as e:  # noqa: BLE001
            if isinstance(e, EXPECTED_ERRORS):
                logs.append(log_path, f"[miniHost] FAILED: {e}")
            else:
                log.exception("deployment %s crashed", dep_id)
                logs.append(log_path, f"[miniHost] FAILED (internal error):\n{traceback.format_exc()}")
            _set(dep_id, status="failed", error=str(e), finished_at=utcnow())
            notify_failure(f"deployment of {name} failed", f"{e}\n\n{logs.tail(log_path, 4000)}")
        finally:
            shutil.rmtree(workdir, ignore_errors=True)


def _best_effort(log_path, what: str, fn, *args) -> None:
    """Post-switch housekeeping must not mark a live deployment as failed."""
    try:
        fn(*args)
    except Exception as e:  # noqa: BLE001
        log.exception("%s failed", what)
        logs.append(log_path, f"[miniHost] warning: {what} failed: {e}")


def _drop_app_row(name: str) -> None:
    with session_scope() as db:
        p = db.scalar(select(Project).where(Project.name == name))
        if p is not None and p.app is not None:
            db.delete(p.app)


def _sync_report_jobs(db, p: Project, docs: list[dict]) -> None:
    """One report job per [[docs]] entry. Its schedule is set in the UI, so a job
    whose report left platform.toml is kept (paused) while it still has one."""
    s = get_settings()
    existing = {j.doc_path: j for j in p.jobs if j.is_report}
    for d in docs:
        j = existing.pop(d["path"], None)
        if j is None:
            db.add(Job(project=p, kind="report", name="report:" + reports.slug(d["path"]),
                       doc_path=d["path"], command_json="[]", enabled=True,
                       timeout_seconds=parse_duration(s.default_job_timeout),
                       memory=s.default_job_memory))
    for j in existing.values():
        if j.schedule_spec is None:
            db.delete(j)


def activate(dep_id: int, release_dir=None) -> None:
    """Make a built deployment the live one: jobs, schedules, docs and app.

    Everything that can reasonably fail (rendering) happens before the switch;
    the steps after it are best-effort and only logged.
    """
    s = get_settings()
    log_path = logs.deployment_log(dep_id)
    with session_scope() as db:
        d = db.get(Deployment, dep_id)
        name, m, rid, image = d.project.name, d.manifest, release_id(d), d.image_tag
        sha = d.commit_sha or ""
        env = project_env(d.project, m)
    docs = m["docs"]
    deploy_docs = [x for x in docs if x["render_on_deploy"]]
    if release_dir is None and deploy_docs and not reports.release_exists(name, rid):
        # rollback to a deployment whose rendered output was pruned
        logs.append(log_path, "[miniHost] re-rendering reports for this version")
        release_dir = reports.render(project=name, image=image, docs=docs, targets=deploy_docs,
                                     release_id=rid, env=env, log_path=log_path,
                                     trigger="rollback", commit=sha)
    elif release_dir is None and deploy_docs:
        release_dir = s.sites_dir / name / "releases" / rid

    # the switch
    with session_scope() as db:
        d = db.get(Deployment, dep_id)
        p = d.project
        p.current_deployment_id = d.id
        existing = {j.name: j for j in p.jobs if not j.is_report}
        for spec in m["jobs"]:
            j = existing.pop(spec["name"], None)
            if j is None:
                j = Job(project=p, name=spec["name"], enabled=True)
                db.add(j)
            j.command_json = json.dumps(spec["command"])
            j.schedule = spec["schedule"]
            j.timeout_seconds = spec["timeout"]
            j.memory = spec["memory"]
            j.render_docs_after = spec["render_docs_after"]
        for j in existing.values():
            if j.schedule_spec:
                logs.append(log_path, f"[miniHost] job {j.name} was removed from platform.toml; "
                                      "its schedule from the UI is dropped too")
            db.delete(j)
        _sync_report_jobs(db, p, docs)
        has_app = m["app"] is not None
        if has_app and p.app is None:
            db.add(App(project=p, state="stopped"))

    _best_effort(log_path, "updating job schedules", jobs.sync_schedules)
    if release_dir is not None:
        _best_effort(log_path, "publishing docs", reports.publish, name, release_dir)
    elif not docs:
        _best_effort(log_path, "removing docs", reports.unpublish, name)
    _best_effort(log_path, "pruning old docs", reports.prune_releases, name, s.keep_deployments)
    if has_app:
        _best_effort(log_path, "restarting the app", apps.restart_if_running, name)
    else:
        _best_effort(log_path, "stopping the app", apps.stop, name, "removed from manifest")
        _best_effort(log_path, "removing the app", _drop_app_row, name)
    _best_effort(log_path, "pruning old images", prune_images, name)


def rollback(dep_id: int) -> None:
    with session_scope() as db:
        d = db.get(Deployment, dep_id)
        if d is None or d.status != "success" or not d.image_tag or not image_exists(d.image_tag):
            raise ValueError("That deployment's image is no longer available; deploy again instead.")
        project_id = d.project_id

    def _do():
        with _project_locks[project_id]:
            log_path = logs.deployment_log(dep_id)
            try:
                logs.append(log_path, "[miniHost] re-activating this deployment (rollback)")
                activate(dep_id)
                logs.append(log_path, "[miniHost] rollback complete")
            except Exception as e:  # noqa: BLE001
                log.exception("rollback to %s failed", dep_id)
                logs.append(log_path, f"[miniHost] rollback FAILED: {e}")

    _executor().submit(_do)


def prune_images(project: str) -> None:
    """Remove images of old deployments, keeping the newest successful ones."""
    keep_n = get_settings().keep_deployments
    with session_scope() as db:
        p = db.scalar(select(Project).where(Project.name == project))
        if p is None:
            keep: set[str] = set()
        else:
            ok = [d.image_tag for d in p.deployments if d.status == "success" and d.image_tag]
            keep = set(ok[:keep_n])
            if p.current_deployment and p.current_deployment.image_tag:
                keep.add(p.current_deployment.image_tag)
    for img in client().images.list(filters={"label": f"platform.project={project}"}):
        tags = set(img.tags)
        if tags & keep:
            continue
        for t in tags or {img.id}:
            try:
                client().images.remove(t, noprune=False)
            except (APIError, ImageNotFound):
                pass  # still in use by a running container; retried next time


def poll_all() -> None:
    """Deploy projects whose branch head moved (for projects with polling enabled)."""
    now = utcnow()
    with session_scope() as db:
        due = []
        for p in db.scalars(select(Project).where(Project.poll_interval_minutes.is_not(None))).all():
            if p.last_polled_at and now - p.last_polled_at < timedelta(minutes=p.poll_interval_minutes):
                continue
            p.last_polled_at = now
            last_sha = p.deployments[0].commit_sha if p.deployments else None
            db.expunge(p)
            due.append((p, last_sha))
    for p, last_sha in due:
        try:
            head = git.remote_head(p)
        except git.GitError as e:
            log.warning("polling %s failed: %s", p.name, e)
            continue
        if head and head != last_sha:
            log.info("polling %s: new commit %s", p.name, head[:12])
            start_deployment(p.id, trigger="poll")


def delete_project(project_id: int) -> None:
    """Remove everything except the project's /data directory."""
    with session_scope() as db:
        p = db.get(Project, project_id)
        name = p.name
    apps.stop(name, "project deleted")
    for kind in ("job", "render"):
        for c in find_containers(kind, name):
            remove_container(c)
    reports.unpublish(name)
    with session_scope() as db:
        p = db.get(Project, project_id)
        for d in p.deployments:
            logs.deployment_log(d.id).unlink(missing_ok=True)
        for j in p.jobs:
            for r in j.runs:
                logs.run_log(r.id).unlink(missing_ok=True)
        p.current_deployment_id = None
        db.flush()
        db.delete(p)
    jobs.sync_schedules()
    prune_images(name)
