"""Turn a cloned repository into a Docker image."""

import subprocess
from pathlib import Path

from jinja2 import Environment, FileSystemLoader

from app.config import get_settings

GENERATED_DOCKERFILE = ".platform.Dockerfile"
DEFAULT_DOCKERIGNORE = """\
.git
.Rproj.user
.Rhistory
renv/library
renv/staging
.venv
**/__pycache__
**/.ipynb_checkpoints
_site
_freeze
"""

_templates = Environment(
    loader=FileSystemLoader(Path(__file__).parent / "dockerfile_templates"),
    keep_trailing_newline=True, trim_blocks=True, lstrip_blocks=True,
)


class BuildError(RuntimeError):
    pass


def render_dockerfile(runtime: str, repo: Path) -> str:
    s = get_settings()
    if runtime == "r":
        return _templates.get_template("r.Dockerfile.j2").render(
            base_image=s.r_base_image,
            has_renv_lock=(repo / "renv.lock").is_file(),
            has_description=(repo / "DESCRIPTION").is_file(),
        )
    return _templates.get_template("python.Dockerfile.j2").render(
        base_image=s.py_base_image,
        has_uv_lock=(repo / "uv.lock").is_file() and (repo / "pyproject.toml").is_file(),
        has_pyproject=(repo / "pyproject.toml").is_file(),
        has_requirements=(repo / "requirements.txt").is_file(),
    )


def image_tag(project: str, sha: str, deployment_id: int) -> str:
    return f"{get_settings().image_prefix}/{project}:{sha[:12]}-d{deployment_id}"


def prepare(runtime: str, repo: Path) -> str:
    """Write the generated Dockerfile (unless the repo has one) and return its name."""
    if not (repo / ".dockerignore").exists():
        (repo / ".dockerignore").write_text(DEFAULT_DOCKERIGNORE)
    if (repo / "Dockerfile").is_file():
        return "Dockerfile"
    (repo / GENERATED_DOCKERFILE).write_text(render_dockerfile(runtime, repo))
    return GENERATED_DOCKERFILE


def build(project: str, repo: Path, dockerfile: str, tag: str, log_path: Path) -> None:
    """Build with the docker CLI (BuildKit), appending output to log_path."""
    cmd = ["docker", "build", "--progress=plain", "-f", str(repo / dockerfile),
           "-t", tag, "--label", f"platform.project={project}", str(repo)]
    with open(log_path, "ab") as log:
        log.write(f"$ {' '.join(cmd)}\n".encode())
        log.flush()
        p = subprocess.run(cmd, stdout=log, stderr=subprocess.STDOUT)
    if p.returncode != 0:
        raise BuildError(f"docker build failed with exit code {p.returncode}")
