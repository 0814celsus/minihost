"""Shared Docker client and helpers for containers the platform owns."""

import os
import threading
from pathlib import Path

import docker
from docker.errors import NotFound
from docker.models.containers import Container

from app.config import get_settings

_client: docker.DockerClient | None = None
_lock = threading.Lock()

LABEL_PROJECT = "platform.project"
LABEL_KIND = "platform.kind"          # app | job | render
LABEL_RUN_ID = "platform.run_id"


def client() -> docker.DockerClient:
    global _client
    with _lock:
        if _client is None:
            _client = docker.from_env(timeout=120)
        return _client


def ensure_network() -> None:
    name = get_settings().docker_network
    try:
        client().networks.get(name)
    except NotFound:
        client().networks.create(name, driver="bridge")


def labels(project: str, kind: str, **extra: str) -> dict[str, str]:
    return {LABEL_PROJECT: project, LABEL_KIND: kind, **extra}


def find_containers(kind: str, project: str | None = None, all: bool = True) -> list[Container]:
    filters = [f"{LABEL_KIND}={kind}"]
    if project:
        filters.append(f"{LABEL_PROJECT}={project}")
    return client().containers.list(all=all, filters={"label": filters})


def project_data_dir(project: str) -> Path:
    """Per-project persistent directory mounted at /data in every container."""
    s = get_settings()
    d = s.data_dir / project
    if not d.exists():
        d.mkdir(parents=True)
        os.chown(d, s.container_uid, s.container_uid)
    return d


def image_exists(tag: str) -> bool:
    try:
        client().images.get(tag)
        return True
    except NotFound:
        return False


def remove_container(c: Container) -> None:
    try:
        c.remove(force=True)
    except NotFound:
        pass
