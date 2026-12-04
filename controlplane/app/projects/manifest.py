"""Parse and validate `platform.toml`, the per-repo project manifest.

The validated manifest is a plain JSON-serializable dict with all defaults
filled in; it is stored on each Deployment so rollbacks use the old manifest.
"""

import re
import tomllib
from pathlib import Path, PurePosixPath
from typing import Any

from apscheduler.triggers.cron import CronTrigger

from app.config import get_settings
from app.durations import parse_duration, parse_memory
from app.runtime import reports

MANIFEST_FILE = "platform.toml"
NAME_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,62}$")
ENV_KEY_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")


class ManifestError(ValueError):
    pass


def _rel_path(value: Any, where: str) -> str:
    if not isinstance(value, str) or not value.strip():
        raise ManifestError(f"{where}: must be a non-empty relative path")
    p = PurePosixPath(value.strip())
    if p.is_absolute() or ".." in p.parts:
        raise ManifestError(f"{where}: must be relative to the repo root without '..' ({value!r})")
    return str(p)


def _command(value: Any, where: str) -> list[str]:
    if isinstance(value, str) and value.strip():
        return ["sh", "-c", value]
    if isinstance(value, list) and value and all(isinstance(x, str) for x in value):
        return list(value)
    raise ManifestError(f"{where}: must be a non-empty string or list of strings")


def _duration(value: Any, where: str) -> int:
    try:
        return parse_duration(value)
    except (ValueError, TypeError) as e:
        raise ManifestError(f"{where}: {e}") from None


def _memory(value: Any, where: str) -> str:
    try:
        return parse_memory(str(value))
    except ValueError as e:
        raise ManifestError(f"{where}: {e}") from None


def _bool(value: Any, where: str) -> bool:
    if not isinstance(value, bool):
        raise ManifestError(f"{where}: must be true or false")
    return value


def _check_keys(table: dict, allowed: set[str], where: str) -> None:
    unknown = set(table) - allowed
    if unknown:
        raise ManifestError(f"{where}: unknown key(s) {', '.join(sorted(unknown))}")


def validate_cron(expr: str) -> None:
    try:
        CronTrigger.from_crontab(expr, timezone=get_settings().timezone)
    except ValueError as e:
        raise ManifestError(f"invalid cron schedule {expr!r}: {e}") from None


def validate(raw: dict[str, Any]) -> dict[str, Any]:
    s = get_settings()
    _check_keys(raw, {"name", "runtime", "app", "docs", "jobs", "env"}, "platform.toml")

    runtime = raw.get("runtime")
    if runtime not in ("r", "python"):
        raise ManifestError("runtime: must be \"r\" or \"python\"")

    out: dict[str, Any] = {"runtime": runtime, "app": None, "docs": [], "jobs": [], "env": {}}

    app = raw.get("app")
    if app is not None:
        if not isinstance(app, dict):
            raise ManifestError("[app] must be a table")
        _check_keys(app, {"entrypoint", "command", "port", "idle_timeout", "memory",
                          "forward_access_token"}, "[app]")
        if "entrypoint" not in app and "command" not in app:
            raise ManifestError("[app]: set either entrypoint (Shiny) or command")
        port = app.get("port", 3838)
        if not isinstance(port, int) or not 1 <= port <= 65535:
            raise ManifestError("[app] port: must be an integer between 1 and 65535")
        out["app"] = {
            "entrypoint": _rel_path(app["entrypoint"], "[app] entrypoint") if "entrypoint" in app else None,
            "command": _command(app["command"], "[app] command") if "command" in app else None,
            "port": port,
            "idle_timeout": _duration(app.get("idle_timeout", s.default_idle_timeout), "[app] idle_timeout"),
            "memory": _memory(app.get("memory", s.default_app_memory), "[app] memory"),
            # send the viewer's single sign-on access token in X-Platform-Access-Token
            "forward_access_token": _bool(app.get("forward_access_token", False),
                                          "[app] forward_access_token"),
        }

    docs = raw.get("docs", [])
    if isinstance(docs, dict):
        docs = [docs]
    if not isinstance(docs, list):
        raise ManifestError("[[docs]] must be an array of tables")
    slugs: dict[str, str] = {}
    for i, d in enumerate(docs):
        where = f"[[docs]] #{i + 1}"
        if not isinstance(d, dict):
            raise ManifestError(f"{where}: must be a table")
        _check_keys(d, {"path", "render_on_deploy"}, where)
        path = _rel_path(d.get("path"), f"{where} path")
        try:
            kind = reports.doc_type(path)
        except ValueError:
            raise ManifestError(f"{where} path: use a .qmd, .md, .Rmd, .ipynb or marimo .py file, "
                                f"or a Quarto project directory ({path!r})") from None
        if kind == "rmarkdown" and runtime != "r":
            raise ManifestError(f"{where}: R Markdown ({path}) needs runtime = \"r\"")
        if kind == "marimo" and runtime != "python":
            raise ManifestError(f"{where}: marimo notebooks ({path}) need runtime = \"python\"")
        s_ = reports.slug(path)
        if s_ in slugs:
            raise ManifestError(f"{where}: {path!r} and {slugs[s_]!r} would publish to the same folder; rename one")
        slugs[s_] = path
        out["docs"].append({
            "path": path,
            "render_on_deploy": _bool(d.get("render_on_deploy", True), f"{where} render_on_deploy"),
        })

    jobs = raw.get("jobs", [])
    if not isinstance(jobs, list):
        raise ManifestError("[[jobs]] must be an array of tables")
    seen: set[str] = set()
    for i, j in enumerate(jobs):
        where = f"[[jobs]] #{i + 1}"
        if not isinstance(j, dict):
            raise ManifestError(f"{where}: must be a table")
        _check_keys(j, {"name", "command", "schedule", "timeout", "memory", "render_docs_after"}, where)
        name = j.get("name")
        if not isinstance(name, str) or not NAME_RE.match(name):
            raise ManifestError(f"{where} name: lowercase letters, digits and dashes only")
        if name in seen:
            raise ManifestError(f"{where}: duplicate job name {name!r}")
        seen.add(name)
        if "command" not in j:
            raise ManifestError(f"{where} ({name}): command is required")
        schedule = j.get("schedule")
        if schedule is not None:
            if not isinstance(schedule, str):
                raise ManifestError(f"{where} ({name}) schedule: must be a cron string")
            validate_cron(schedule)
        out["jobs"].append({
            "name": name,
            "command": _command(j["command"], f"{where} command"),
            "schedule": schedule,
            "timeout": _duration(j.get("timeout", s.default_job_timeout), f"{where} timeout"),
            "memory": _memory(j.get("memory", s.default_job_memory), f"{where} memory"),
            "render_docs_after": _bool(j.get("render_docs_after", False), f"{where} render_docs_after"),
        })

    env = raw.get("env", {})
    if not isinstance(env, dict):
        raise ManifestError("[env] must be a table")
    for k, v in env.items():
        if not ENV_KEY_RE.match(k):
            raise ManifestError(f"[env]: invalid variable name {k!r}")
        if not isinstance(v, (str, int, float, bool)):
            raise ManifestError(f"[env] {k}: must be a scalar value")
        out["env"][k] = str(v).lower() if isinstance(v, bool) else str(v)

    if out["app"] is None and not out["docs"] and not out["jobs"]:
        raise ManifestError("platform.toml declares nothing to run: add [app], [[docs]] or [[jobs]]")
    return out


def load(repo_dir: Path) -> dict[str, Any]:
    path = repo_dir / MANIFEST_FILE
    if not path.is_file():
        raise ManifestError(f"{MANIFEST_FILE} not found in repository root")
    try:
        raw = tomllib.loads(path.read_text())
    except tomllib.TOMLDecodeError as e:
        raise ManifestError(f"{MANIFEST_FILE} is not valid TOML: {e}") from None
    m = validate(raw)
    for entry in ([m["app"]] if m["app"] and m["app"]["entrypoint"] else []):
        if not (repo_dir / entry["entrypoint"]).exists():
            raise ManifestError(f"[app] entrypoint {entry['entrypoint']!r} does not exist in the repo")
    for d in m["docs"]:
        f = repo_dir / d["path"]
        if not f.exists():
            raise ManifestError(f"[[docs]] path {d['path']!r} does not exist in the repo")
        if f.is_dir() != (reports.doc_type(d["path"]) == "quarto" and not f.suffix):
            raise ManifestError(f"[[docs]] path {d['path']!r}: expected a file with a known "
                                "extension or a Quarto project directory")
        if reports.doc_type(d["path"]) == "marimo" and "marimo.App" not in f.read_text(errors="replace"):
            raise ManifestError(f"[[docs]] path {d['path']!r} is a .py file but not a marimo notebook")
    return m
