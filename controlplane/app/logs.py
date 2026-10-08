"""Log file locations and helpers."""

from pathlib import Path

from app.config import get_settings


def deployment_log(deployment_id: int) -> Path:
    d = get_settings().logs_dir / "deployments"
    d.mkdir(parents=True, exist_ok=True)
    return d / f"{deployment_id}.log"


def run_log(run_id: int) -> Path:
    d = get_settings().logs_dir / "runs"
    d.mkdir(parents=True, exist_ok=True)
    return d / f"{run_id}.log"


def append(path: Path, text: str) -> None:
    with open(path, "a") as f:
        f.write(text if text.endswith("\n") else text + "\n")


def tail(path: Path, max_bytes: int = 200_000) -> str:
    if not path.is_file():
        return ""
    size = path.stat().st_size
    with open(path, "rb") as f:
        if size > max_bytes:
            f.seek(size - max_bytes)
        data = f.read()
    text = data.decode(errors="replace")
    return ("…(truncated)…\n" + text) if size > max_bytes else text
