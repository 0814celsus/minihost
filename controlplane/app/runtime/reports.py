"""Render a project's reports in its image, publish them atomically and keep
a browsable history of previous renders.

Supported reports ([[docs]] entries): Quarto files (.qmd/.md) and project
directories, R Markdown (.Rmd), Jupyter notebooks (.ipynb, executed) and marimo
notebooks (.py).

Layout on disk (served by the static container):

    sites/<p>/releases/<id>/<slug>/     rendered output, one folder per report so
                                        URLs stay stable when reports are added
    sites/<p>/current -> releases/<id>  /docs/<p>/            (swapped atomically)
    sites/<p>/history/<slug>/<stamp>/   /docs/<p>/_history/<slug>/<stamp>/
"""

import html
import json
import os
import re
import shlex
import shutil
import time
from datetime import datetime
from pathlib import Path, PurePosixPath
from zoneinfo import ZoneInfo

from app.config import get_settings
from app.durations import parse_duration
from app.runtime.containers import follow, start_container
from app.runtime.docker_client import labels

INDEX_MARKER = "<!-- platform-index -->"
DOC_TYPES = {".qmd": "quarto", ".md": "quarto", ".rmd": "rmarkdown", ".ipynb": "jupyter", ".py": "marimo"}
TYPE_LABELS = {"quarto": "Quarto", "rmarkdown": "R Markdown", "jupyter": "Jupyter", "marimo": "marimo"}


class RenderError(RuntimeError):
    pass


def doc_type(path: str) -> str:
    """'quarto' for Quarto files and project directories, else by extension."""
    suffix = PurePosixPath(path).suffix.lower()
    if suffix == "":
        return "quarto"
    if suffix not in DOC_TYPES:
        raise ValueError(f"unsupported report type {suffix!r}")
    return DOC_TYPES[suffix]


def slug(path: str) -> str:
    p = PurePosixPath(path)
    stem = str(p.with_suffix("")) if p.suffix else str(p)
    return re.sub(r"[^a-z0-9]+", "-", stem.lower()).strip("-") or "doc"


def entry_file(path: str) -> str:
    """The HTML page a report's render produces (relative to its slot)."""
    p = PurePosixPath(path)
    return f"{p.stem}.html" if p.suffix else "index.html"


def slot(doc: dict, docs: list[dict]) -> str:
    """The report's folder inside a release (and under /docs/<project>/)."""
    return slug(doc["path"])


def latest_url(project: str, doc: dict, docs: list[dict]) -> str:
    s = slot(doc, docs)
    return f"/docs/{project}/" + (f"{s}/" if s else "") + entry_file(doc["path"])


def _r_string(s: str) -> str:
    return '"' + s.replace("\\", "\\\\").replace('"', '\\"') + '"'


def render_command(doc: dict, out: str) -> str:
    """Shell command that renders one report into the directory `out`."""
    src = "/app/" + doc["path"]
    kind = doc_type(doc["path"])
    q = shlex.quote
    if kind == "quarto":
        return f"quarto render {q(src)} --output-dir {q(out)}"
    if kind == "jupyter":
        return f"quarto render {q(src)} --execute --output-dir {q(out)}"
    if kind == "rmarkdown":
        expr = (f"rmarkdown::render({_r_string(src)}, output_dir = {_r_string(out)}, "
                f"intermediates_dir = tempdir(), quiet = TRUE)")
        return f"mkdir -p {q(out)} && Rscript -e {q(expr)}"
    p = PurePosixPath(src)  # marimo: run from the notebook's folder so relative paths work
    target = f"{out}/{p.stem}.html"
    return (f"mkdir -p {q(out)} && (cd {q(str(p.parent))} && "
            f"marimo export html {q(p.name)} -o {q(target)} --no-include-code)")


def render_script(docs: list[dict], targets: list[dict]) -> str:
    lines = ["set -e"]
    for d in targets:
        s = slot(d, docs)
        out = "/out" + (f"/{s}" if s else "")
        lines.append(f"echo {shlex.quote('[miniHost] rendering ' + d['path'] + ' (' + TYPE_LABELS[doc_type(d['path'])] + ')')}")
        lines.append(render_command(d, out))
    return "\n".join(lines)


def _write_index(release: Path, project: str, docs: list[dict]) -> None:
    """Add an index page unless the render produced its own (e.g. a Quarto website)."""
    index = release / "index.html"
    if index.exists() and INDEX_MARKER not in index.read_text(errors="replace"):
        return
    if len(docs) == 1:
        target = html.escape(f'{slug(docs[0]["path"])}/{entry_file(docs[0]["path"])}')
        body = f'<meta http-equiv="refresh" content="0; url={target}"><a href="{target}">{target}</a>'
    else:
        items = "".join(
            f'<li><a href="{html.escape(slug(d["path"]))}/{html.escape(entry_file(d["path"]))}">'
            f'{html.escape(d["path"])}</a></li>'
            for d in docs if (release / slug(d["path"])).exists())
        body = f"<h1>{html.escape(project)}</h1><ul>{items}</ul>"
    index.write_text(
        f'<!doctype html>{INDEX_MARKER}<html><head><meta charset="utf-8"><title>{html.escape(project)}</title>'
        f"</head><body>{body}</body></html>\n")


def _project_dir(project: str) -> Path:
    return get_settings().sites_dir / project


def current_release(project: str) -> str | None:
    link = _project_dir(project) / "current"
    return os.readlink(link).split("/")[-1] if link.is_symlink() else None


def current_release_dir(project: str) -> Path | None:
    rid = current_release(project)
    return _project_dir(project) / "releases" / rid if rid else None


def release_exists(project: str, release_id: str) -> bool:
    return (_project_dir(project) / "releases" / release_id).is_dir()


def render(*, project: str, image: str, docs: list[dict], targets: list[dict], release_id: str,
           env: dict[str, str], log_path: Path, trigger: str, commit: str = "",
           run_id: int | None = None, timeout_seconds: int | None = None, on_start=None) -> Path:
    """Render `targets` into a new release (not yet published) and return it.

    Reports not in `targets` are carried over from the live release, so one
    report can be refreshed on its own schedule without touching the others.
    """
    s = get_settings()
    release = _project_dir(project) / "releases" / release_id
    if release.exists():
        shutil.rmtree(release)
    release.mkdir(parents=True)
    base = current_release_dir(project)
    target_paths = {d["path"] for d in targets}
    if base is not None and base.is_dir():
        for d in docs:
            src = base / slug(d["path"])
            if d["path"] not in target_paths and src.is_dir():
                shutil.copytree(src, release / slug(d["path"]), symlinks=True)
    os.chown(release, s.container_uid, s.container_uid)

    container = start_container(
        project=project, image=image, command=["sh", "-c", render_script(docs, targets)], env=env,
        labels=labels(project, "render"), memory=s.default_job_memory, cpus=s.job_cpus,
        extra_volumes={str(release): {"bind": "/out", "mode": "rw"}})
    if on_start is not None:
        on_start(container)
    timeout = timeout_seconds or parse_duration(s.default_job_timeout)
    result = follow(container, log_path, time.time() + timeout)
    if not result.ok:
        shutil.rmtree(release, ignore_errors=True)
        reason = "timed out" if result.timed_out else f"exit code {result.exit_code}"
        raise RenderError(f"rendering failed ({reason})")
    _write_index(release, project, docs)
    for d in targets:
        _snapshot(project, release, d, docs, trigger=trigger, commit=commit, run_id=run_id)
    return release


def publish(project: str, release: Path) -> None:
    """Atomically point sites/<project>/current at the release."""
    base = _project_dir(project)
    tmp = base / f".current-{datetime.now().timestamp()}"
    os.symlink(Path("releases") / release.name, tmp)
    os.replace(tmp, base / "current")


def prune_releases(project: str, keep: int) -> None:
    releases_dir = _project_dir(project) / "releases"
    if not releases_dir.is_dir():
        return
    current = current_release(project)
    releases = sorted(releases_dir.iterdir(), key=lambda p: p.stat().st_mtime, reverse=True)
    for r in releases[keep:]:
        if r.name != current:
            shutil.rmtree(r, ignore_errors=True)


def unpublish(project: str) -> None:
    shutil.rmtree(_project_dir(project), ignore_errors=True)


# ---- history -------------------------------------------------------------------

def _history_dir(project: str, path: str) -> Path:
    return _project_dir(project) / "history" / slug(path)


def _snapshot(project: str, release: Path, doc: dict, docs: list[dict], *, trigger: str, commit: str,
              run_id: int | None) -> None:
    s = get_settings()
    now = datetime.now(ZoneInfo(s.timezone))
    stamp = now.strftime("%Y%m%d-%H%M%S") + (f"-r{run_id}" if run_id else "")
    src = release / slot(doc, docs)
    dest = _history_dir(project, doc["path"]) / stamp
    dest.parent.mkdir(parents=True, exist_ok=True)
    if dest.exists():
        shutil.rmtree(dest)
    shutil.copytree(src, dest, symlinks=True)
    (dest / "_meta.json").write_text(json.dumps({
        "rendered_at": now.isoformat(timespec="seconds"), "trigger": trigger, "commit": commit[:12],
        "run_id": run_id, "entry": entry_file(doc["path"])}))
    versions_dir = dest.parent
    for old in sorted(versions_dir.iterdir(), reverse=True)[s.keep_report_versions:]:
        shutil.rmtree(old, ignore_errors=True)


def versions(project: str, doc: dict) -> list[dict]:
    """Previous renders of a report, newest first."""
    d = _history_dir(project, doc["path"])
    if not d.is_dir():
        return []
    out = []
    for v in sorted(d.iterdir(), reverse=True):
        try:
            meta = json.loads((v / "_meta.json").read_text())
        except (OSError, ValueError):
            continue
        out.append({**meta, "rendered_at": datetime.fromisoformat(meta["rendered_at"]),
                    "url": f"/docs/{project}/_history/{slug(doc['path'])}/{v.name}/{meta['entry']}"})
    return out
