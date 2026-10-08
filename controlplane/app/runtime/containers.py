"""Run a one-off container (job or Quarto render) to completion with a timeout,
streaming its output into a log file."""

import threading
import time
from dataclasses import dataclass
from pathlib import Path

from docker.errors import APIError, NotFound
from docker.models.containers import Container

from app.config import get_settings
from app.runtime.docker_client import client, project_data_dir, remove_container


@dataclass
class RunResult:
    exit_code: int | None
    timed_out: bool

    @property
    def ok(self) -> bool:
        return self.exit_code == 0 and not self.timed_out


def start_container(*, project: str, image: str, command: list[str], env: dict[str, str],
                    labels: dict[str, str], memory: str, cpus: float,
                    extra_volumes: dict[str, dict] | None = None, name: str | None = None) -> Container:
    s = get_settings()
    volumes = {str(project_data_dir(project)): {"bind": "/data", "mode": "rw"}}
    volumes.update(extra_volumes or {})
    return client().containers.run(
        image, command, detach=True, name=name, labels=labels,
        environment={"PLATFORM_PROJECT": project, "TZ": s.timezone, **env},
        volumes=volumes, working_dir="/app", network=s.docker_network,
        mem_limit=memory, nano_cpus=int(cpus * 1e9), init=True,
    )


def follow(container: Container, log_path: Path, deadline: float, since: int | None = None) -> RunResult:
    """Stream logs until the container exits or the deadline passes; then remove it.

    `since` (epoch seconds) skips output already captured, when re-attaching after a restart.
    """
    timed_out = threading.Event()
    done = threading.Event()

    def _killer():
        remaining = deadline - time.time()
        if remaining > 0 and done.wait(remaining):
            return
        timed_out.set()
        try:
            container.kill()
        except (NotFound, APIError):
            pass

    killer = threading.Thread(target=_killer, daemon=True)
    killer.start()
    try:
        with open(log_path, "ab") as f:
            for chunk in container.logs(stream=True, follow=True, stdout=True, stderr=True, since=since):
                f.write(chunk)
                f.flush()
        status = container.wait()
        exit_code = status.get("StatusCode")
    except NotFound:
        exit_code = None
    finally:
        done.set()
        remove_container(container)
    if timed_out.is_set():
        with open(log_path, "a") as f:
            f.write("\n[platform] killed: exceeded timeout\n")
    return RunResult(exit_code=exit_code, timed_out=timed_out.is_set())


def run_to_completion(*, timeout_seconds: int, log_path: Path, **kwargs) -> RunResult:
    container = start_container(**kwargs)
    return follow(container, log_path, time.time() + timeout_seconds)
