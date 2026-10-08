"""Git operations: shallow clone of a project's branch and remote HEAD lookup.

Credentials are never put in URLs or logs: tokens go through an HTTP
Authorization header, SSH deploy keys through a temporary key file.
"""

import base64
import os
import subprocess
import tempfile
from collections.abc import Iterator
from contextlib import contextmanager
from pathlib import Path

from app.config import get_settings
from app.crypto import decrypt
from app.models import Project


class GitError(RuntimeError):
    pass


@contextmanager
def _git_env(project: Project) -> Iterator[tuple[dict[str, str], list[str]]]:
    env = {**os.environ, "GIT_TERMINAL_PROMPT": "0"}
    args: list[str] = []
    key_file = None
    try:
        if project.git_token_enc:
            user = project.git_username or "git"
            cred = base64.b64encode(f"{user}:{decrypt(project.git_token_enc)}".encode()).decode()
            args = ["-c", f"http.extraHeader=Authorization: Basic {cred}"]
        if project.ssh_key_enc:
            fd, key_file = tempfile.mkstemp(prefix="deploykey-")
            with os.fdopen(fd, "w") as f:
                f.write(decrypt(project.ssh_key_enc).strip() + "\n")
            known_hosts = get_settings().root / "known_hosts"
            env["GIT_SSH_COMMAND"] = (
                f"ssh -i {key_file} -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new "
                f"-o UserKnownHostsFile={known_hosts}")
        yield env, args
    finally:
        if key_file:
            os.unlink(key_file)


def _run(cmd: list[str], env: dict[str, str], cwd: Path | None = None, timeout: int = 300) -> str:
    try:
        p = subprocess.run(cmd, env=env, cwd=cwd, capture_output=True, text=True, timeout=timeout)
    except subprocess.TimeoutExpired:
        raise GitError(f"git timed out after {timeout}s") from None
    if p.returncode != 0:
        raise GitError(p.stderr.strip() or p.stdout.strip() or f"git exited with {p.returncode}")
    return p.stdout


def clone(project: Project, dest: Path, commit: str | None = None) -> tuple[str, str]:
    """Clone `project.branch` into dest. Returns (sha, subject line)."""
    with _git_env(project) as (env, args):
        if commit is None:
            _run(["git", *args, "clone", "--depth", "1", "--branch", project.branch,
                  "--single-branch", project.git_url, str(dest)], env)
        else:
            _run(["git", *args, "clone", "--branch", project.branch, "--single-branch",
                  project.git_url, str(dest)], env)
            _run(["git", "checkout", "--quiet", commit], env, cwd=dest)
        sha = _run(["git", "rev-parse", "HEAD"], env, cwd=dest).strip()
        subject = _run(["git", "log", "-1", "--format=%s"], env, cwd=dest).strip()
    return sha, subject


def remote_head(project: Project) -> str | None:
    with _git_env(project) as (env, args):
        out = _run(["git", *args, "ls-remote", project.git_url, f"refs/heads/{project.branch}"],
                   env, timeout=60)
    line = out.strip().splitlines()
    return line[0].split()[0] if line else None
