"""Environment variables injected into a project's containers."""

from app.crypto import decrypt
from app.models import Project


def project_env(project: Project, manifest: dict | None) -> dict[str, str]:
    """Manifest [env] values, overridden by the project's (encrypted) secrets."""
    env = dict((manifest or {}).get("env", {}))
    for s in project.secrets:
        env[s.key] = decrypt(s.value_enc)
    return env
