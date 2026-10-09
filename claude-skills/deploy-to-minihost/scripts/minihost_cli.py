#!/usr/bin/env python3
"""Command-line helper for miniHost, the self-hosted platform (stdlib only).

Configuration (env vars override files):
  PLATFORM_URL        default https://minihost.strigo.lab (or ~/.config/platform/url)
  PLATFORM_TOKEN      API token                          (or ~/.config/platform/token)
  PLATFORM_CA_FILE    CA certificate to trust for HTTPS  (or ~/.config/platform/ca.crt;
                      not needed where miniHost's CA is in the system trust store)
  PLATFORM_GIT_HOST   SSH host with the bare repos       default db-02.strigo.lab
  PLATFORM_GIT_DIR    bare repo directory                default /var/lib/platform/git

Commands (run with -h for options):
  whoami                         check URL + token
  check [DIR]                    validate platform.toml and the repo before deploying
  push NAME [DIR]                create the bare repo if needed and push HEAD to it
  ensure-project NAME            create the project on the platform if it doesn't exist
  deploy NAME                    deploy and wait; prints the failure log on error
  app-check NAME                 start the app and wait until it is healthy (or failed)
  status NAME                    project summary: live version, URLs, app, jobs, reports
  run NAME JOB_OR_REPORT         run a job / render a report now and wait
  secret set NAME KEY            set a secret; the value is read from stdin
  secret rm NAME KEY
  schedule NAME JOB_OR_REPORT …  calendar schedule (daily/weekly/monthly); for a job it
                                 replaces the cron line from platform.toml
  unschedule NAME JOB_OR_REPORT  remove it (a job falls back to its platform.toml cron)
  share NAME WHO [--coowner]     share with a user (username or e-mail; people who haven't
                                 logged in yet get access at their first login)
  unshare NAME WHO
Exit code is 0 on success, 1 on failure, 2 on usage/config errors.
"""

import argparse
import json
import os
import re
import ssl
import subprocess
import sys
import tempfile
import time
import tomllib
import urllib.error
import urllib.request
from pathlib import Path

CONFIG_DIR = Path.home() / ".config" / "platform"
NAME_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,62}$")


# ---- config & HTTP ----------------------------------------------------------------

def _setting(env: str, file: str, default: str | None = None) -> str | None:
    if os.environ.get(env):
        return os.environ[env].strip()
    f = CONFIG_DIR / file
    if f.is_file():
        return f.read_text().strip()
    return default


def base_url() -> str:
    return _setting("PLATFORM_URL", "url", "https://minihost.strigo.lab").rstrip("/")


def _ssl_context():
    ctx = ssl.create_default_context()
    ca = os.environ.get("PLATFORM_CA_FILE") or (str(CONFIG_DIR / "ca.crt") if (CONFIG_DIR / "ca.crt").is_file() else None)
    if ca:
        ctx.load_verify_locations(ca)
    return ctx


def token() -> str:
    t = _setting("PLATFORM_TOKEN", "token")
    if not t:
        die("No API token. Create one under Account → API tokens in miniHost, then:\n"
            "  mkdir -p ~/.config/platform && echo '<token>' > ~/.config/platform/token "
            "&& chmod 600 ~/.config/platform/token", code=2)
    return t


def die(msg: str, code: int = 1):
    print(f"error: {msg}", file=sys.stderr)
    sys.exit(code)


def api(method: str, path: str, body=None, raw: bool = False, text_body: str | None = None):
    """Call the API. Returns parsed JSON (or (text, headers) when raw)."""
    data, headers = None, {"Authorization": f"Bearer {token()}", "Accept": "application/json"}
    if text_body is not None:
        data, headers["Content-Type"] = text_body.encode(), "text/plain"
    elif body is not None:
        data, headers["Content-Type"] = json.dumps(body).encode(), "application/json"
    req = urllib.request.Request(base_url() + "/api/v1" + path, data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=60, context=_ssl_context()) as r:
            payload = r.read().decode(errors="replace")
            return (payload, r.headers) if raw else (json.loads(payload) if payload else None)
    except urllib.error.HTTPError as e:
        payload = e.read().decode(errors="replace")
        try:
            detail = json.loads(payload)
        except ValueError:
            detail = payload
        raise ApiError(e.code, detail) from None
    except urllib.error.URLError as e:
        hint = ""
        if "CERTIFICATE_VERIFY_FAILED" in str(e.reason):
            hint = ("\nminiHost's certificate isn't trusted here: copy certs/minihost-ca.crt from the server "
                    "to ~/.config/platform/ca.crt (or set PLATFORM_CA_FILE)")
        die(f"can't reach {base_url()}: {e.reason}{hint}", code=2)


class ApiError(Exception):
    def __init__(self, status, detail):
        self.status, self.detail = status, detail
        msg = detail.get("detail") or detail.get("error") if isinstance(detail, dict) else detail
        super().__init__(f"HTTP {status}: {msg}")


# ---- helpers --------------------------------------------------------------------------

def git(*args, cwd=None, check=True) -> str:
    p = subprocess.run(["git", *args], cwd=cwd, capture_output=True, text=True)
    if check and p.returncode != 0:
        die(f"git {' '.join(args)} failed: {p.stderr.strip() or p.stdout.strip()}")
    return p.stdout.rstrip()


def git_dir() -> str:
    return os.environ.get("PLATFORM_GIT_DIR", "/var/lib/platform/git")


def repo_path(name: str) -> str:
    return f"{git_dir()}/{name}.git"


def follow_log(kind: str, ident: int, quiet: bool = False) -> tuple[str, str]:
    """Poll a deployment/run log until finished. Returns (full log, path saved to)."""
    offset, chunks, last_dot = 0, [], time.time()
    while True:
        text, headers = api("GET", f"/{kind}/{ident}/log?offset={offset}", raw=True)
        offset = int(headers.get("X-Log-Offset", offset))
        if text:
            chunks.append(text)
            if not quiet:
                for line in text.splitlines():
                    # "[platform]" is the prefix of logs written before the rename to miniHost
                    if line.startswith(("[miniHost]", "[platform]")) and " platform.toml:" not in line:
                        print("  " + line, flush=True)
        if headers.get("X-Finished") == "true" and not text:
            break
        if text:
            last_dot = time.time()
        elif time.time() - last_dot > 30 and not quiet:
            print("  … still working", flush=True)
            last_dot = time.time()
        time.sleep(2)
    full = "".join(chunks)
    out = Path(tempfile.gettempdir()) / f"platform-{kind[:-1]}-{ident}.log"
    out.write_text(full)
    return full, str(out)


ERROR_RE = re.compile(
    r"(?i)(^error\b|\berror:|\berror in\b|traceback|could not|can't find|cannot open|there is no package|"
    r"modulenotfounderror|importerror|no solution found|not found|failed to|exited with|did not become healthy)")


def interesting_tail(log: str, before: int = 4, after: int = 22) -> str:
    """The part of a failed log that explains the failure, without BuildKit noise."""
    lines = []
    for raw in log.splitlines():
        if raw.startswith("------") or raw.startswith(" > [") or re.match(r"^\s*\d+ \|", raw):
            continue  # Docker's repeated summary of the failed step
        line = re.sub(r"^#\d+ (\d+\.\d+ )?", "", raw).rstrip()
        if not line or re.match(r"^(sha256:|extracting|DONE|CACHED|resolve |transferring|\[internal\])", line):
            continue
        lines.append(line)
    hits = [i for i, l in enumerate(lines) if ERROR_RE.search(l) and not l.startswith(("[miniHost] cloning", "[platform] cloning"))]
    if not hits:
        return "\n".join(lines[-40:])
    first = hits[0]
    picked = lines[max(0, first - before):first + after]
    tail = [l for l in lines[-3:] if l not in picked]
    return "\n".join(picked + (["…"] + tail if tail else []))


def find_job(project: dict, ident: str) -> dict:
    for j in project["jobs"]:
        if j["name"] == ident:
            return {"id": j["id"], "label": j["name"]}
    for r in project["reports"]:
        if r["path"] == ident or Path(r["path"]).name == ident:
            return {"id": r["job_id"], "label": r["path"]}
    names = [j["name"] for j in project["jobs"]] + [r["path"] for r in project["reports"]]
    die(f"no job or report {ident!r} in {project['name']}; available: {', '.join(names) or 'none'}")


# ---- commands -------------------------------------------------------------------------

def cmd_whoami(a):
    me = api("GET", "/me")
    role = "admin" if me["is_admin"] else ("publisher" if me.get("is_publisher") else "viewer")
    print(f"{base_url()}: logged in as {me['username']} ({role}, {me['auth_source']}); "
          f"timezone {me['timezone']}")
    if not me.get("can_create_projects", me["is_admin"]):
        die("creating and deploying projects needs the publisher role (Keycloak role platform-publisher) "
            "or admin; co-owners can still run jobs, schedule and share")


def cmd_check(a):
    root = Path(a.dir).resolve()
    problems, warnings = [], []
    toml = root / "platform.toml"
    if not toml.is_file():
        die(f"no platform.toml in {root}")
    try:
        raw = tomllib.loads(toml.read_text())
    except tomllib.TOMLDecodeError as e:
        die(f"platform.toml is not valid TOML: {e}")
    try:
        manifest = api("POST", "/validate", text_body=toml.read_text())["manifest"]
    except ApiError as e:
        die(f"platform.toml rejected: {e.detail.get('error') if isinstance(e.detail, dict) else e.detail}")

    tracked = set(git("ls-files", cwd=root, check=False).splitlines()) if (root / ".git").exists() else None
    if tracked is None:
        problems.append("not a git repository (run git init and commit)")
    elif "platform.toml" not in tracked:
        problems.append("platform.toml is not committed")

    def must_exist(rel: str, what: str):
        p = root / rel
        if not p.exists():
            problems.append(f"{what} {rel!r} does not exist")
        elif tracked is not None and p.is_file() and rel not in tracked:
            problems.append(f"{what} {rel!r} is not committed")
        elif tracked is not None and p.is_dir() and not any(t.startswith(rel.rstrip("/") + "/") for t in tracked):
            problems.append(f"{what} {rel!r} has no committed files")

    app = manifest.get("app")
    if app and app.get("entrypoint"):
        must_exist(app["entrypoint"], "[app] entrypoint")
    for d in manifest["docs"]:
        must_exist(d["path"], "[[docs]] path")
        if d["path"].endswith(".py") and (root / d["path"]).is_file() and "marimo.App" not in (root / d["path"]).read_text(errors="replace"):
            problems.append(f"{d['path']} is listed as a report but is not a marimo notebook")
    for j in manifest["jobs"]:
        for part in j["command"]:
            if re.search(r"\.(R|r|py|sh|qmd|Rmd)$", part) and (root / part).exists():
                must_exist(part, f"job {j['name']} script")

    rt = manifest["runtime"]
    if rt == "r":
        if not (root / "renv.lock").is_file() and not (root / "DESCRIPTION").is_file():
            warnings.append("no renv.lock or DESCRIPTION: only the base image packages are available "
                            "(shiny, bslib, rmarkdown, knitr, jsonlite, renv, pak)")
        for f in ("renv.lock", "DESCRIPTION"):
            if (root / f).is_file():
                must_exist(f, "dependency file")
    else:
        dep = [f for f in ("uv.lock", "pyproject.toml", "requirements.txt") if (root / f).is_file()]
        if not dep:
            warnings.append("no requirements.txt / pyproject.toml: only the base image packages are available "
                            "(shiny, marimo, jupyter, pyyaml)")
        for f in dep:
            must_exist(f, "dependency file")
        if (root / "pyproject.toml").is_file() and not (root / "uv.lock").is_file():
            warnings.append("pyproject.toml without uv.lock: dependencies resolve at build time (run `uv lock` for reproducible builds)")
    if (root / "Dockerfile").is_file():
        warnings.append("repo has its own Dockerfile: it replaces the generated one (must put code in /app, USER app)")

    if tracked is not None:
        dirty = git("status", "--porcelain", cwd=root, check=False)
        if dirty:
            warnings.append("uncommitted changes (only committed files are deployed):\n    "
                            + "\n    ".join(dirty.splitlines()[:15]))
        risky = [t for t in tracked if re.search(r"(^|/)(\.env(\..*)?|.*\.pem|.*\.key|id_rsa.*|\.Renviron|credentials.*\.json)$", t)]
        if risky:
            warnings.append("files that look like secrets are committed: " + ", ".join(risky)
                            + " (use platform secrets instead)")
        big = [t for t in tracked if (root / t).is_file() and (root / t).stat().st_size > 50_000_000]
        if big:
            warnings.append("large files committed (>50 MB): " + ", ".join(big) + " (put data in /data instead)")

    summary = [f"runtime {rt}"]
    if app:
        summary.append(f"app {app['entrypoint'] or ' '.join(app['command'])} (idle stop {app['idle_timeout']}s)")
    if manifest["docs"]:
        summary.append("reports " + ", ".join(d["path"] for d in manifest["docs"]))
    if manifest["jobs"]:
        summary.append("jobs " + ", ".join(f"{j['name']}" + (f" [{j['schedule']}]" if j["schedule"] else "")
                                           for j in manifest["jobs"]))
    print("platform.toml OK: " + "; ".join(summary))
    for w in warnings:
        print(f"warning: {w}")
    for p in problems:
        print(f"problem: {p}")
    sys.exit(1 if problems else 0)


def _ssh_host() -> str:
    return os.environ.get("PLATFORM_GIT_HOST", "db-02.strigo.lab")


def cmd_push(a):
    if not NAME_RE.match(a.name):
        die("project names: lowercase letters, digits and dashes")
    root = Path(a.dir).resolve()
    if not (root / ".git").exists():
        die(f"{root} is not a git repository")
    head = git("rev-parse", "--verify", "HEAD", cwd=root, check=False)
    if not head:
        die("the repository has no commits yet")
    path = repo_path(a.name)
    local = os.access(git_dir(), os.W_OK)
    if local:
        if not Path(path).exists():
            git("init", "--quiet", "--bare", "-b", a.branch, path)
            print(f"created bare repo {path}")
        url = path
    else:
        host = _ssh_host()
        r = subprocess.run(["ssh", "-o", "BatchMode=yes", host,
                            f"test -d {path} || git init --quiet --bare -b {a.branch} {path}"],
                           capture_output=True, text=True)
        if r.returncode != 0:
            die(f"can't create {path} on {host} over ssh: {r.stderr.strip()}")
        url = f"ssh://{host}{path}"
    remotes = git("remote", cwd=root).splitlines()
    if a.remote in remotes:
        if git("remote", "get-url", a.remote, cwd=root) != url:
            git("remote", "set-url", a.remote, url, cwd=root)
    else:
        git("remote", "add", a.remote, url, cwd=root)
    p = subprocess.run(["git", "push", a.remote, f"HEAD:refs/heads/{a.branch}"] + (["--force"] if a.force else []),
                       cwd=root, capture_output=True, text=True)
    if p.returncode != 0:
        die(f"push failed: {p.stderr.strip()}\n(if the branch diverged, retry with --force only when you are sure)")
    print(f"pushed {head[:12]} to {url} ({a.branch})")


def cmd_ensure_project(a):
    try:
        p = api("GET", f"/projects/{a.name}")
        print(f"project {a.name} exists (git {p['git_url']}, branch {p['branch']}, visibility {p['visibility']})")
        if p["git_url"] != repo_path(a.name):
            print(f"note: it deploys from {p['git_url']}, not {repo_path(a.name)}")
        return
    except ApiError as e:
        if e.status != 404:
            die(str(e))
    p = api("POST", "/projects", {"name": a.name, "git_url": repo_path(a.name), "branch": a.branch,
                                  "visibility": a.visibility, "description": a.description or ""})
    print(f"created project {a.name}: {p['urls']['manage']}")


def cmd_deploy(a):
    r = api("POST", f"/projects/{a.name}/deploy")
    d = r["deployment"]
    print(("joined running" if r["already_running"] else "started") + f" deployment #{d['id']}: {d['page']}")
    if a.no_wait:
        return
    log, path = follow_log("deployments", d["id"], quiet=a.quiet)
    d = api("GET", f"/deployments/{d['id']}")
    if d["status"] == "success":
        p = api("GET", f"/projects/{a.name}")
        print(f"\nSUCCESS: {d['commit'][:12]} '{d['message']}' is live")
        for k, v in p["urls"].items():
            if v:
                print(f"  {k:8} {v}")
        print(f"full log: {path}")
        return
    print(f"\nFAILED: {d['error']}\n--- log excerpt ---\n{interesting_tail(log)}\n--- full log: {path}")
    sys.exit(1)


def cmd_app_check(a):
    try:
        state = api("POST", f"/projects/{a.name}/app/start")["state"]
    except ApiError as e:
        die(str(e))
    deadline = time.time() + a.timeout
    while time.time() < deadline:
        s = api("GET", f"/projects/{a.name}/app")
        if s["state"] == "running":
            print(f"app is running: {base_url()}/apps/{a.name}/")
            return
        if s["state"] == "failed":
            logs, _ = api("GET", f"/projects/{a.name}/app/logs", raw=True)
            print(f"FAILED: app did not start\n{(s['error'] or '').strip()}\n--- app log (tail) ---\n"
                  + "\n".join(logs.splitlines()[-60:]))
            sys.exit(1)
        time.sleep(2)
    print(f"app still {state} after {a.timeout}s; check {base_url()}/projects/{a.name}")
    sys.exit(1)


def cmd_status(a):
    p = api("GET", f"/projects/{a.name}")
    if a.json:
        print(json.dumps(p, indent=2))
        return
    live = p["live"]
    print(f"{p['name']}: {p['description'] or ''}\n  git {p['git_url']} ({p['branch']}), visibility {p['visibility']}")
    print(f"  live: #{live['id']} {live['commit'][:12]} {live['message']!r}" if live else "  live: not deployed")
    if p["deploying"]:
        print(f"  deploying now: #{p['deploying']['id']} ({p['deploying']['status']})")
    for k, v in p["urls"].items():
        if v:
            print(f"  {k:8} {v}")
    if p["app"]:
        print(f"  app: {p['app']['state']}")
    for j in p["jobs"]:
        last = j["last_run"]
        if j.get("calendar_schedule"):
            when = j["calendar_schedule"] + (f"; replaces cron {j['schedule']}" if j["schedule"] else "")
        else:
            when = f"cron {j['schedule']}" if j["schedule"] else "manual only"
        print(f"  job {j['name']}: {when}{'' if j['enabled'] else ' (paused)'}"
              + (f", next {j['next_run']}" if j.get("next_run") and j["enabled"] else "")
              + f"; last run: {last['status'] + ' ' + last['created_at'] if last else 'never'}")
    for r in p["reports"]:
        print(f"  report {r['path']} ({r['type']}): {r['schedule'] or 'not scheduled'}"
              + (f", next {r['next_run']}" if r["next_run"] else "") + f", {r['versions']} version(s)"
              + ("" if r["in_live_version"] else "  [not in live platform.toml]"))
    if p["secrets"]:
        print(f"  secrets: {', '.join(p['secrets'])}")
    print(f"  your role: {p.get('role')}" + ("" if p.get("can_deploy", True) else " (can't deploy)"))
    people = [f"{m['username']} ({m['role']}{', invited' if m['pending'] else ''})" for m in p.get("members", [])]
    print(f"  shared with: {', '.join(people) or 'nobody'}"
          + (" + every logged-in user" if p["visibility"] == "all_users" else ""))


def cmd_run(a):
    p = api("GET", f"/projects/{a.name}")
    j = find_job(p, a.target)
    r = api("POST", f"/jobs/{j['id']}/run")
    print(f"run #{r['id']} of {j['label']}: {r['page']}")
    if a.no_wait:
        return
    log, path = follow_log("runs", r["id"], quiet=True)
    r = api("GET", f"/runs/{r['id']}")
    if r["status"] == "success":
        print(f"SUCCESS ({r['status']}); log: {path}")
        return
    print(f"{r['status'].upper()}: {r['error'] or ''} exit code {r['exit_code']}\n"
          f"--- log excerpt ---\n{interesting_tail(log)}\n--- full log: {path}")
    sys.exit(1)


def cmd_secret(a):
    if a.action == "set":
        value = sys.stdin.read()
        if value.endswith("\n"):
            value = value[:-1]
        if not value:
            die("pipe the value on stdin, e.g. printf %s \"$VALUE\" | minihost_cli.py secret set NAME KEY")
        api("PUT", f"/projects/{a.name}/secrets/{a.key}", {"value": value})
        print(f"secret {a.key} set on {a.name} (applies to new runs/renders and the next app start)")
    else:
        api("DELETE", f"/projects/{a.name}/secrets/{a.key}")
        print(f"secret {a.key} removed from {a.name}")


WEEKDAYS = ["mon", "tue", "wed", "thu", "fri", "sat", "sun"]


def cmd_schedule(a):
    p = api("GET", f"/projects/{a.name}")
    j = find_job(p, a.report)
    hour, _, minute = a.at.partition(":")
    body = {"start": a.start or time.strftime("%Y-%m-%d"), "hour": int(hour), "minute": int(minute or 0)}
    if a.tz:
        body["timezone"] = a.tz
    if a.daily:
        body["frequency"] = "daily"
    elif a.weekly:
        days = [d.strip().lower()[:3] for d in a.weekly.split(",")]
        if any(d not in WEEKDAYS for d in days):
            die("--weekly takes day names, e.g. mon,thu")
        body.update(frequency="weekly", weekdays=[WEEKDAYS.index(d) for d in days])
    else:
        body.update(frequency="monthly", month_day=a.monthly)
    r = api("PUT", f"/jobs/{j['id']}/schedule", body)
    print(f"{j['label']}: {r['schedule']}")
    if r.get("warning"):
        print(f"warning: {r['warning']}")
    print("next runs: " + ", ".join(x[:16].replace("T", " ") for x in r["next_runs"][:3]))


def cmd_unschedule(a):
    p = api("GET", f"/projects/{a.name}")
    j = find_job(p, a.report)
    r = api("DELETE", f"/jobs/{j['id']}/schedule")
    print(f"schedule removed from {j['label']}; now: {r['now']}")


def cmd_share(a):
    role = "coowner" if a.coowner else "viewer"
    r = api("PUT", f"/projects/{a.name}/access/{a.who}", {"role": role})
    if r["result"] == "invited":
        print(f"{a.who} hasn't logged in yet: invited as {role}; access starts at their first login")
    else:
        print(f"{a.who} is now {role} of {a.name}")


def cmd_unshare(a):
    r = api("DELETE", f"/projects/{a.name}/access/{a.who}")
    print(f"removed {a.who} from {a.name}" if r["removed"] else f"{a.who} had no access to {a.name}")


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("whoami").set_defaults(func=cmd_whoami)
    c = sub.add_parser("check")
    c.add_argument("dir", nargs="?", default=".")
    c.set_defaults(func=cmd_check)
    c = sub.add_parser("push")
    c.add_argument("name")
    c.add_argument("dir", nargs="?", default=".")
    c.add_argument("--branch", default="main")
    c.add_argument("--remote", default="platform")
    c.add_argument("--force", action="store_true")
    c.set_defaults(func=cmd_push)
    c = sub.add_parser("ensure-project")
    c.add_argument("name")
    c.add_argument("--branch", default="main")
    c.add_argument("--visibility", choices=["restricted", "all_users"], default="restricted")
    c.add_argument("--description")
    c.set_defaults(func=cmd_ensure_project)
    c = sub.add_parser("deploy")
    c.add_argument("name")
    c.add_argument("--no-wait", action="store_true")
    c.add_argument("--quiet", action="store_true")
    c.set_defaults(func=cmd_deploy)
    c = sub.add_parser("app-check")
    c.add_argument("name")
    c.add_argument("--timeout", type=int, default=180)
    c.set_defaults(func=cmd_app_check)
    c = sub.add_parser("status")
    c.add_argument("name")
    c.add_argument("--json", action="store_true")
    c.set_defaults(func=cmd_status)
    c = sub.add_parser("run")
    c.add_argument("name")
    c.add_argument("target", help="job name or report path")
    c.add_argument("--no-wait", action="store_true")
    c.set_defaults(func=cmd_run)
    c = sub.add_parser("secret")
    c.add_argument("action", choices=["set", "rm"])
    c.add_argument("name")
    c.add_argument("key")
    c.set_defaults(func=cmd_secret)
    c = sub.add_parser("schedule")
    c.add_argument("name")
    c.add_argument("report", metavar="job_or_report", help="job name or report path from platform.toml")
    freq = c.add_mutually_exclusive_group(required=True)
    freq.add_argument("--daily", action="store_true")
    freq.add_argument("--weekly", metavar="DAYS", help="e.g. mon,thu")
    freq.add_argument("--monthly", metavar="DAY", help="1-31 or last")
    c.add_argument("--at", required=True, help="HH:MM (minutes 00/15/30/45)")
    c.add_argument("--start", help="YYYY-MM-DD, default today")
    c.add_argument("--tz", help="default: the platform timezone")
    c.set_defaults(func=cmd_schedule)
    c = sub.add_parser("unschedule")
    c.add_argument("name")
    c.add_argument("report", metavar="job_or_report")
    c.set_defaults(func=cmd_unschedule)
    for alias in ("share", "grant"):
        c = sub.add_parser(alias)
        c.add_argument("name")
        c.add_argument("who", help="username or e-mail")
        c.add_argument("--coowner", action="store_true", help="may also run jobs, schedule, share (and deploy, if publisher)")
        c.set_defaults(func=cmd_share)
    c = sub.add_parser("unshare")
    c.add_argument("name")
    c.add_argument("who")
    c.set_defaults(func=cmd_unshare)
    a = ap.parse_args()
    try:
        a.func(a)
    except ApiError as e:
        die(str(e))


if __name__ == "__main__":
    main()
