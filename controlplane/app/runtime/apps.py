"""Shiny (or other web) apps that start on demand and stop when idle.

Routing: a running app container carries Traefik labels that route
/apps/<project>/ to it. Traefik ignores containers whose Docker healthcheck is
not yet "healthy", so while an app starts (or after it was stopped) requests
fall through to the control plane, which serves the "waking up" page.

Idleness: an app is idle when neither its network counters changed nor a
forwardAuth check for it happened within its idle_timeout.
"""

import logging
import threading
import time
from collections import defaultdict
from datetime import UTC, datetime

from docker.errors import APIError, NotFound
from docker.models.containers import Container
from sqlalchemy import select

from app.config import get_settings
from app.db import session_scope, utcnow
from app.models import App, Project
from app.projects.env import project_env
from app.runtime.docker_client import (LABEL_PROJECT, client, find_containers, labels,
                                       project_data_dir, remove_container)

log = logging.getLogger(__name__)

CONTAINER_PREFIX = "platform-app-"
START_TIMEOUT_SECONDS = 180
KEEP_LOG_FILES = 20
# Traffic per reaper interval below this is background noise (ARP/IPv6 neighbor
# discovery on the bridge, websocket pings of an idle tab), not a user.
ACTIVITY_THRESHOLD_BYTES = 4096

_last_request: dict[str, float] = {}
_net_seen: dict[str, tuple[int, float]] = {}  # container id -> (bytes at last check, last active)
_locks: defaultdict[str, threading.Lock] = defaultdict(threading.Lock)
_starting: set[str] = set()
_starting_lock = threading.Lock()


class AppNotAvailable(Exception):
    pass


def record_request(project: str) -> None:
    _last_request[project] = time.time()


def is_idle(*, now: float, idle_timeout: int, started_at: float, net_changed_at: float | None,
            last_request: float | None) -> bool:
    last = max(started_at, net_changed_at or 0, last_request or 0)
    return now - last > idle_timeout


def net_activity(prev: tuple[int, float] | None, nbytes: int, now: float) -> tuple[int, float]:
    """New (bytes, last_active) for a container whose counters now read nbytes."""
    if prev is None:
        return nbytes, now
    last_bytes, last_active = prev
    return nbytes, (now if nbytes - last_bytes >= ACTIVITY_THRESHOLD_BYTES else last_active)


def _r_string(s: str) -> str:
    return "'" + s.replace("\\", "\\\\").replace("'", "\\'") + "'"


def app_command(manifest: dict) -> list[str]:
    app = manifest["app"]
    if app["command"]:
        return app["command"]
    port = app["port"]
    if manifest["runtime"] == "r":
        return ["R", "-q", "-e", f"shiny::runApp({_r_string(app['entrypoint'])}, host = '0.0.0.0', "
                                 f"port = {port}, launch.browser = FALSE)"]
    return ["shiny", "run", "--host", "0.0.0.0", "--port", str(port), app["entrypoint"]]


def traefik_labels(project: str, port: int) -> dict[str, str]:
    r = f"app-{project}"
    return {
        "traefik.enable": "true",
        "traefik.docker.network": get_settings().docker_network,
        f"traefik.http.routers.{r}.rule": f"PathPrefix(`/apps/{project}/`)",
        f"traefik.http.routers.{r}.entrypoints": "websecure",
        f"traefik.http.routers.{r}.tls": "true",
        f"traefik.http.routers.{r}.priority": "100",
        f"traefik.http.routers.{r}.middlewares": f"platform-auth@file,{r}-strip",
        f"traefik.http.middlewares.{r}-strip.stripprefix.prefixes": f"/apps/{project}",
        f"traefik.http.services.{r}.loadbalancer.server.port": str(port),
    }


def _health(c: Container) -> str:
    """'starting' | 'healthy' | 'unhealthy' | 'exited'."""
    c.reload()
    if c.status != "running":
        return "exited"
    return c.attrs["State"].get("Health", {}).get("Status", "starting")


def _save_logs(project: str, c: Container) -> str:
    """Persist a container's logs before removal; return the last lines."""
    d = get_settings().logs_dir / "apps" / project
    d.mkdir(parents=True, exist_ok=True)
    try:
        data = c.logs(timestamps=True)
    except (NotFound, APIError):
        return ""
    stamp = datetime.now().strftime("%Y%m%d-%H%M%S")
    (d / f"{stamp}.log").write_bytes(data)
    for old in sorted(d.glob("*.log"), reverse=True)[KEEP_LOG_FILES:]:
        old.unlink(missing_ok=True)
    return "\n".join(data.decode(errors="replace").splitlines()[-30:])


def _set_state(project: str, **fields) -> None:
    with session_scope() as db:
        p = db.scalar(select(Project).where(Project.name == project))
        if p is None or p.app is None:
            return
        for k, v in fields.items():
            setattr(p.app, k, v)


def ensure_running(project: str) -> str:
    """Start the app in the background if needed. Returns its current state."""
    with session_scope() as db:
        p = db.scalar(select(Project).where(Project.name == project))
        if p is None or p.app is None or not p.manifest or not p.manifest.get("app"):
            raise AppNotAvailable(project)
        state = p.app.state
    if state == "running" and find_containers("app", project, all=False):
        return state
    with _starting_lock:
        if project in _starting:
            return "starting"
        _starting.add(project)
    _set_state(project, state="starting", error=None)
    threading.Thread(target=_start, args=(project,), daemon=True, name=f"start-{project}").start()
    return "starting"


def _start(project: str) -> None:
    s = get_settings()
    try:
        with _locks[project]:
            with session_scope() as db:
                p = db.scalar(select(Project).where(Project.name == project))
                if p is None or p.current_deployment is None:
                    return
                manifest = p.manifest
                image = p.current_deployment.image_tag
                env = project_env(p, manifest)
            for c in find_containers("app", project):
                remove_container(c)
            _make_room(exclude=project)
            port = manifest["app"]["port"]
            c = client().containers.run(
                image, app_command(manifest), detach=True, name=CONTAINER_PREFIX + project,
                labels={**labels(project, "app"), **traefik_labels(project, port)},
                environment={"PLATFORM_PROJECT": project, "TZ": s.timezone, **env},
                volumes={str(project_data_dir(project)): {"bind": "/data", "mode": "rw"}},
                working_dir="/app", network=s.docker_network,
                mem_limit=manifest["app"]["memory"], nano_cpus=int(s.app_cpus * 1e9), init=True,
                healthcheck={"test": ["CMD", "bash", "-c", f"exec 3<>/dev/tcp/127.0.0.1/{port}"],
                             "interval": 3_000_000_000, "timeout": 2_000_000_000, "retries": 3},
            )
            _set_state(project, container_id=c.id, started_at=utcnow(), last_activity=utcnow())
            record_request(project)
            deadline = time.time() + START_TIMEOUT_SECONDS
            while time.time() < deadline:
                h = _health(c)
                if h == "healthy":
                    _set_state(project, state="running")
                    log.info("app %s is running", project)
                    return
                if h in ("exited", "unhealthy"):
                    break
                time.sleep(1)
            tail = _save_logs(project, c)
            remove_container(c)
            _set_state(project, state="failed", container_id=None,
                       error=f"App did not become healthy.\n\n{tail}")
            log.warning("app %s failed to start", project)
    except Exception as e:  # noqa: BLE001 - surface any failure on the app page
        log.exception("starting app %s failed", project)
        _set_state(project, state="failed", error=str(e))
    finally:
        with _starting_lock:
            _starting.discard(project)


def stop(project: str, reason: str = "manual") -> None:
    with _locks[project]:
        for c in find_containers("app", project):
            _save_logs(project, c)
            _net_seen.pop(c.id, None)
            remove_container(c)
        _set_state(project, state="stopped", container_id=None)
    log.info("app %s stopped (%s)", project, reason)


def restart_if_running(project: str) -> None:
    """After a new deployment: replace a running app with the new image."""
    if find_containers("app", project, all=False):
        stop(project, "redeploy")
        ensure_running(project)


def _last_active(project: str, c: Container) -> float:
    seen = _net_seen.get(c.id)
    return max(seen[1] if seen else 0, _last_request.get(project, 0))


def _make_room(exclude: str) -> None:
    running = [c for c in find_containers("app", all=False) if c.labels.get(LABEL_PROJECT) != exclude]
    excess = len(running) + 1 - get_settings().max_running_apps
    if excess <= 0:
        return
    running.sort(key=lambda c: _last_active(c.labels[LABEL_PROJECT], c))
    for c in running[:excess]:
        stop(c.labels[LABEL_PROJECT], "capacity")


def _docker_time(value: str, default: float) -> float:
    """Parse Docker's '2026-10-08T15:30:12.123456789Z' into epoch seconds."""
    try:
        return datetime.strptime(value[:19], "%Y-%m-%dT%H:%M:%S").replace(tzinfo=UTC).timestamp()
    except ValueError:
        return default


def status(project: str) -> tuple[str, str | None]:
    """(state, error) where a running-but-not-yet-healthy app reports 'starting'."""
    with session_scope() as db:
        p = db.scalar(select(Project).where(Project.name == project))
        if p is None or p.app is None:
            raise AppNotAvailable(project)
        state, error = p.app.state, p.app.error
    if project in _starting:
        return "starting", None
    if state == "running":
        containers = find_containers("app", project, all=False)
        if not containers:
            return "stopped", None
        if _health(containers[0]) != "healthy":
            return "starting", None
    return state, error


def _net_bytes(c: Container) -> int:
    stats = c.stats(stream=False, one_shot=True)
    return sum(n.get("rx_bytes", 0) + n.get("tx_bytes", 0) for n in (stats.get("networks") or {}).values())


def reap() -> None:
    """Stop idle apps and clean up apps whose process died. Runs periodically."""
    now = time.time()
    with session_scope() as db:
        timeouts = {p.name: p.manifest["app"]["idle_timeout"]
                    for p in db.scalars(select(Project)).all() if p.manifest and p.manifest.get("app")}
    for c in find_containers("app"):
        project = c.labels.get(LABEL_PROJECT, "")
        if project in _starting:
            continue
        if c.status != "running":
            tail = _save_logs(project, c)
            remove_container(c)
            _set_state(project, state="failed", container_id=None, error=f"App exited.\n\n{tail}")
            continue
        if project not in timeouts:  # project deleted or app removed from manifest
            stop(project, "removed")
            continue
        try:
            nbytes = _net_bytes(c)
        except (NotFound, APIError):
            continue
        _net_seen[c.id] = net_activity(_net_seen.get(c.id), nbytes, now)
        started_at = _docker_time(c.attrs["State"].get("StartedAt", ""), default=now)
        last = max(_last_active(project, c), started_at)
        _set_state(project, last_activity=datetime.fromtimestamp(last, UTC).replace(tzinfo=None))
        if is_idle(now=now, idle_timeout=timeouts[project], started_at=started_at,
                   net_changed_at=_net_seen[c.id][1], last_request=_last_request.get(project)):
            stop(project, "idle")


def reconcile() -> None:
    """Bring DB app states in line with the containers that actually exist."""
    running: dict[str, Container] = {}
    for c in find_containers("app"):
        project = c.labels.get(LABEL_PROJECT, "")
        if c.status == "running":
            running[project] = c
        else:
            _save_logs(project, c)
            remove_container(c)
    with session_scope() as db:
        for a in db.scalars(select(App)).all():
            c = running.get(a.project.name)
            if c is None:
                if a.state in ("running", "starting"):
                    a.state, a.container_id = "stopped", None
            else:
                a.state, a.container_id = "running", c.id
