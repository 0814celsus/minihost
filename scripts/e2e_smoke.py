#!/usr/bin/env python3
"""End-to-end smoke test against a running platform (stdlib only).

Expects bare repos for the examples under /var/lib/platform/git/<name>.git and an
admin account. Usage:

    scripts/e2e_smoke.py --base http://localhost --user admin --password ...

Creates projects r-sales, py-shiny and py-report (deleting existing ones with
those names), deploys them and checks docs, apps, jobs and access control.
"""

import argparse
import http.cookiejar
import json
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request


class Client:
    def __init__(self, base: str):
        self.base = base.rstrip("/")
        self.jar = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar),
                                                  _NoRedirect())
        self.csrf = ""

    def request(self, method, path, data=None, headers=None):
        body = urllib.parse.urlencode(data).encode() if data is not None else None
        h = {"Accept": "text/html", **(headers or {})}
        req = urllib.request.Request(self.base + path, data=body, method=method, headers=h)
        try:
            with self.opener.open(req, timeout=60) as r:
                return r.status, r.headers, r.read().decode(errors="replace")
        except urllib.error.HTTPError as e:
            return e.code, e.headers, e.read().decode(errors="replace")

    def get(self, path, **kw):
        return self.request("GET", path, **kw)

    def post(self, path, data=None, **kw):
        return self.request("POST", path, data={"csrf": self.csrf, **(data or {})}, **kw)

    def login(self, user, password):
        _, _, html = self.get("/login")
        self.csrf = re.search(r'name="csrf" value="([^"]+)"', html).group(1)
        status, _, body = self.post("/login", {"username": user, "password": password, "next": "/"})
        err = re.findall(r'class="error">([^<]*)', body)
        check(status == 303, f"login as {user}" + (f" ({status} {err})" if status != 303 else ""))
        _, _, html = self.get("/account")
        self.csrf = re.search(r'name="csrf" value="([^"]+)"', html).group(1)


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def check(cond, what):
    print(("  ok   " if cond else "  FAIL ") + what)
    if not cond:
        sys.exit(1)


def wait_for(fn, what, timeout=900, interval=3):
    deadline = time.time() + timeout
    while time.time() < deadline:
        result = fn()
        if result:
            return result
        time.sleep(interval)
    check(False, f"{what} (timed out after {timeout}s)")


def deploy(c: Client, name: str, visibility: str):
    c.post(f"/projects/{name}/delete", {"confirm": name})
    status, headers, _ = c.post("/projects", {
        "name": name, "git_url": f"/var/lib/platform/git/{name}.git", "branch": "main",
        "visibility": visibility, "deploy_now": "true"})
    check(status == 303 and "/deployments/" in headers["Location"], f"create {name}")
    dep_path = headers["Location"]

    def done():
        _, _, html = c.get(dep_path)
        m = re.search(r'<h1>Deployment #\d+</h1><span class="badge s-(\w+)"', html)
        return m and m.group(1) in ("success", "failed") and m.group(1)

    t0 = time.time()
    result = wait_for(done, f"deployment of {name}")
    check(result == "success", f"{name} deployed ({time.time() - t0:.0f}s)")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", default="https://minihost.strigo.lab")
    ap.add_argument("--user", default="admin")
    ap.add_argument("--password", required=True)
    ap.add_argument("--restart-cmd", help="shell command that restarts the control plane mid-job")
    args = ap.parse_args()

    anon = Client(args.base)
    wait_for(lambda: anon.get("/healthz")[0] == 200, "control plane ready", timeout=120, interval=1)
    status, headers, _ = anon.get("/docs/r-sales/")
    check(status == 302 and "/login?next=" in headers["Location"], "anonymous docs request -> login")

    c = Client(args.base)
    c.login(args.user, args.password)

    print("deploy")
    deploy(c, "py-shiny", "all_users")
    deploy(c, "r-sales", "restricted")
    deploy(c, "py-report", "restricted")

    print("docs")
    status, _, html = c.get("/docs/r-sales/")
    check(status == 200, "r-sales docs index served")
    status, _, html = c.get("/docs/r-sales/report/report.html")
    check(status == 200 and "Sales report" in html, "r-sales report rendered at deploy")
    check(c.get("/docs/r-sales/monthly/monthly.html")[0] == 200, "R Markdown report rendered")
    s, _, html = c.get("/docs/py-report/notebook/notebook.html")
    check(s == 200 and "measurements, rendered" in html, "Jupyter notebook executed and rendered")
    s, _, html = c.get("/docs/py-report/dashboard/dashboard.html")
    check(s == 200 and "marimo" in html.lower(), "marimo notebook exported")

    print("report schedules")
    _, _, page = c.get("/projects/r-sales")
    rid = re.search(r'/schedules/(\d+)"[^>]*>Schedule', page[page.index("monthly.Rmd"):]).group(1)
    versions_before = c.get("/reports/r-sales")[2].count("/_history/monthly/")
    s, h, _ = c.post(f"/jobs/{rid}/run")

    def report_done():
        _, _, h2 = c.get(h["Location"])
        m = re.search(r'run #\d+</h1><span class="badge s-(\w+)"', h2)
        return m and m.group(1) not in ("queued", "running") and m.group(1)

    check(wait_for(report_done, "render now", 300) == "success", "Render now: monthly.Rmd rendered on its own")
    reports_page = c.get("/reports/r-sales")[2]
    check(reports_page.count("/_history/monthly/") == versions_before + 1, "a new version appears in the history")
    old = re.findall(r'href="(/docs/r-sales/_history/monthly/[^"]+)"', reports_page)[-1]
    check(c.get(old)[0] == 200, "previous version is viewable")
    check(c.get("/docs/r-sales/report/report.html")[0] == 200, "other report untouched")
    s, h, _ = c.post(f"/schedules/{rid}", {"frequency": "monthly", "start": "2026-11-01", "hour": "6",
                                           "minute": "0", "timezone": "Europe/Vienna", "month_day": "1"})
    _, _, page = c.get("/projects/r-sales")
    check(s == 303 and "Monthly on the 1st at 06:00 (Europe/Vienna)" in page and "next Sun 1 Nov, 06:00 CET" in page,
          "monthly schedule saved and registered with the scheduler")

    print("jobs")
    _, _, html = c.get("/projects/r-sales")
    job_id = re.search(r'href="/jobs/(\d+)"><strong>refresh-data', html).group(1)
    status, headers, _ = c.post(f"/jobs/{job_id}/run")
    run_path = headers["Location"]

    def run_done():
        _, _, h = c.get(run_path)
        m = re.search(r'run #\d+</h1><span class="badge s-(\w+)"', h)
        return m and m.group(1) not in ("queued", "running") and m.group(1)

    check(wait_for(run_done, "refresh-data run", timeout=300) == "success", "refresh-data job succeeded")
    _, _, log = c.get(run_path)
    check("wrote 360 rows" in log and "reports re-rendered" in log, "job log captured, reports re-rendered")
    status, _, html = c.get("/docs/r-sales/report/report.html")
    check(status == 200 and "No data yet" not in html, "report now shows data")

    print("apps")
    for name in ("py-shiny", "r-sales"):
        c.post(f"/api/apps/{name}/stop", headers={"X-CSRF-Token": c.csrf})
        status, _, html = c.get(f"/apps/{name}/")
        check(status == 503 and "Starting" in html, f"{name}: wake page while stopped")

        def healthy(name=name):
            s, _, body = c.get(f"/api/apps/{name}/status", headers={"Accept": "application/json"})
            state = json.loads(body)["state"] if s == 200 else None
            return state in ("running", "failed") and state

        t0 = time.time()
        check(wait_for(healthy, f"{name} start", timeout=180, interval=1) == "running",
              f"{name}: app became healthy ({time.time() - t0:.0f}s)")

        def routed(name=name):
            s, _, body = c.get(f"/apps/{name}/")
            return s == 200 and "shiny" in body.lower()

        check(wait_for(routed, f"{name} routed", timeout=30, interval=1), f"{name}: served by the app container")

    print("job edge cases")
    deploy(c, "e2e-jobs", "restricted")
    _, _, html = c.get("/projects/e2e-jobs")
    job_ids = dict((n, i) for i, n in re.findall(r'href="/jobs/(\d+)"><strong>([\w-]+)', html))

    def run(job):
        _, headers, _ = c.post(f"/jobs/{job_ids[job]}/run")
        return headers["Location"]

    def final(run_path, timeout=300):
        def done():
            _, _, h = c.get(run_path)
            m = re.search(r'run #\d+</h1><span class="badge s-(\w+)"', h)
            return m and m.group(1) not in ("queued", "running") and (m.group(1), h)
        return wait_for(done, run_path, timeout=timeout)

    status, html = final(run("fail"))
    check(status == "failed" and "exit code 3" in html and "about to fail" in html, "failing job: failed, exit code 3, log kept")
    status, html = final(run("slow"))
    check(status == "timed_out" and "exceeded timeout" in html, "slow job: killed at its timeout")

    def ticked():
        _, _, h = c.get(f"/jobs/{job_ids['tick']}")
        return re.search(r'<span class="badge s-success">success</span></td>\s*<td class="small">schedule', h)
    check(wait_for(ticked, "scheduled tick run", timeout=150, interval=5), "cron job ran on schedule (renv.lock deps)")

    long_run = run("long")
    wait_for(lambda: 'class="badge s-running"' in c.get(long_run)[2], "long job started", timeout=60, interval=1)
    time.sleep(3)
    if args.restart_cmd:
        import subprocess
        subprocess.run(args.restart_cmd, shell=True, check=True, capture_output=True)
        wait_for(lambda: anon.get("/healthz")[0] == 200, "control plane back", timeout=120, interval=1)
        status, html = final(long_run, timeout=120)
        check(status == "success" and "re-attached" in html and "step 40" in html,
              "running job survived a control-plane restart")
    else:
        check(final(long_run, timeout=120)[0] == "success", "long job finished")

    print("access control")
    viewer_pw = "viewer-pass-123"
    _, _, html = c.get("/users")
    if ">e2e-viewer<" not in html:
        c.post("/users", {"username": "e2e-viewer", "password": viewer_pw})
    v = Client(args.base)
    _, _, page = v.get("/login?local=1")
    v.csrf = re.search(r'"X-CSRF-Token": "([^"]+)"', page).group(1)
    status, _, body = v.post("/login", {"username": "e2e-viewer", "password": viewer_pw, "next": "/"})
    if status == 403 and "disabled" in body:
        print("  skip viewer checks: local viewer logins are off (PLATFORM_LOCAL_LOGIN); "
              "use scripts/oidc_smoke.py with a Keycloak viewer")
    else:
        check(status == 303, "login as e2e-viewer")
        _, _, portal = v.get("/")
        check("py-shiny" in portal and "r-sales" not in portal, "viewer sees only shared projects")
        check(v.get("/apps/r-sales/")[0] in (403, 404), "viewer blocked from restricted app")
        check(v.get("/docs/r-sales/")[0] == 403, "viewer blocked from restricted docs")
        check(v.get("/reports/r-sales")[0] == 404, "viewer blocked from restricted reports page")
        check(v.get("/apps/py-shiny/")[0] in (200, 503), "viewer can open the shared app (or its wake-up page)")
        check(v.get("/projects/py-shiny")[0] == 403, "viewer can't open admin pages")

    print("cleanup")
    c.post("/projects/e2e-jobs/delete", {"confirm": "e2e-jobs"})
    _, _, html = c.get("/users")
    m = re.search(r'e2e-viewer</strong>[\s\S]*?action="/users/(\d+)/delete"', html)
    if m:
        c.post(f"/users/{m.group(1)}/delete")
    _, _, html = c.get("/users")
    check("e2e-viewer" not in html and "e2e-jobs" not in c.get("/")[2], "removed e2e-jobs project and e2e-viewer user")
    print("all checks passed")


if __name__ == "__main__":
    main()
