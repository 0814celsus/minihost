# platform.toml and project layout

Contents: reference · what each container gets · recipes (R Shiny, Python Shiny,
other web apps, jobs, reports, job + app + report together) · dependencies ·
custom Dockerfile

## Reference

```toml
runtime = "r"                      # "r" or "python" (required)

[app]                              # optional: one web app per project
entrypoint = "app.R"               # Shiny: app file (app.R / app.py) or a directory with app.R or ui.R+server.R
# command = ["sh", "-c", "..."]    # instead of entrypoint: any web server; must listen on 0.0.0.0:<port>
port = 3838                        # default 3838
idle_timeout = "30m"               # stopped after this long without traffic; wakes on the next visit
memory = "2g"
forward_access_token = false       # true: the viewer's Keycloak access token in X-Platform-Access-Token

[[docs]]                           # optional, repeatable: one report each
path = "report.qmd"                # .qmd/.md, .Rmd (runtime r only), .ipynb (executed on render),
                                   # marimo .py (runtime python only), or a Quarto project directory
render_on_deploy = true            # false: rendered only on its schedule / "Render now" / by a job

[[jobs]]                           # optional, repeatable
name = "nightly-etl"               # lowercase letters, digits, dashes
command = ["Rscript", "etl.R"]     # list, or a string run with sh -c
schedule = "0 2 * * *"             # cron in the platform timezone (Europe/Vienna); omit = manual only
timeout = "1h"                     # killed after this (default 1h)
memory = "4g"                      # default 4g
render_docs_after = true           # re-render all reports after a successful run

[env]                              # non-secret environment variables
MODE = "production"
```

Rules the validator enforces: unknown keys are errors; paths are relative to the repo root
without `..`; job names are unique; two reports may not map to the same folder (`a.qmd` and
`a.Rmd` collide); at least one of `[app]`, `[[docs]]`, `[[jobs]]` must exist.

Schedules come in two forms. A job's `schedule` is a cron string in platform.toml (versioned
with the code). Any job or report can also get a calendar schedule with `$P schedule` (or in
the UI): daily / weekly on chosen days / monthly, stored on the platform and kept across
redeploys. For a job, the calendar schedule replaces the cron line until it is removed. Reports
can only be scheduled that way.

## What every container gets

- The repo at `/app` (working directory), running as an unprivileged user.
- `/data`: persistent and shared by the app, the jobs and the report renders of the project. This is
  how a job hands data to the app and the reports. Nothing else persists: files written to `/app` are lost.
- Environment: `[env]` values, the project's secrets, `PLATFORM_PROJECT`, `TZ`.
- Network access, including the internet.

Apps get the logged-in user in the `X-Platform-User` header
(R: `session$request$HTTP_X_PLATFORM_USER`, Python Shiny: `session.http_conn.headers["x-platform-user"]`).
With `forward_access_token = true` they also get the viewer's single sign-on access token in
`X-Platform-Access-Token` (R: `session$request$HTTP_X_PLATFORM_ACCESS_TOKEN`), for calling other
services as that person, e.g. PostgreSQL with OAuth (`PGOAUTHTOKEN`). The server must allow it
(`PLATFORM_FORWARD_ACCESS_TOKENS`), otherwise the header is empty; the deploy log says so. Read it
when the Shiny session starts: the token is valid for minutes, and a new page load brings a fresh one.
Apps are served under `/apps/<name>/` with the prefix stripped, so they must use **relative**
URLs (Shiny does by default).

## Recipes

### R Shiny app
```toml
runtime = "r"
[app]
entrypoint = "app.R"        # or "app" for a folder with ui.R + server.R
```
Dependencies: `renv.lock` (see below). Shiny, bslib, rmarkdown, knitr, jsonlite are in the base image.

### Python Shiny app
```toml
runtime = "python"
[app]
entrypoint = "app.py"       # file that defines `app = App(...)`
```
Dependencies: `requirements.txt`, or `pyproject.toml` + `uv.lock`.

### Other web apps (`command` + `port`)
The server must bind `0.0.0.0` and the given port. The platform strips `/apps/<name>` before the
request reaches the app, so the app sees `/`, while the browser's URLs contain the prefix:
- Dash: `Dash(__name__, requests_pathname_prefix="/apps/<name>/", routes_pathname_prefix="/")`,
  run with `gunicorn -b 0.0.0.0:3838 app:server`.
- FastAPI: `command = ["uvicorn", "main:app", "--host", "0.0.0.0", "--port", "3838", "--root-path", "/apps/<name>"]`.
- Plumber (R): `command = ["Rscript", "-e", "plumber::pr_run(plumber::pr('api.R'), host='0.0.0.0', port=3838)"]`.
- Streamlit: not verified on this platform (its frontend needs a base path that matches what
  the server sees). Prefer Shiny for Python, or run `app-check` and test in the browser.

### Scheduled script
```toml
runtime = "python"
[[jobs]]
name = "fetch-prices"
command = ["python", "fetch.py"]
schedule = "*/30 6-20 * * 1-5"   # every 30 min, 06–20h, Mon–Fri
timeout = "10m"
```
Write results to `/data/...`. A job that should run only on demand has no `schedule`.

### Reports
```toml
runtime = "python"
[[docs]]
path = "weekly.qmd"            # Quarto with Python: front matter needs `jupyter: python3`
[[docs]]
path = "analysis.ipynb"        # executed with the python3 kernel on every render
[[docs]]
path = "dashboard.py"          # marimo notebook (must contain `app = marimo.App(...)`)
```
R projects: `.qmd` with R chunks (knitr engine) and `.Rmd` (rendered with `rmarkdown::render`).
Reports render at deploy *before* any job has run, so they should handle missing `/data` files
gracefully (show "no data yet") — or set `render_on_deploy = false`.
Published at `/docs/<name>/<report-folder>/<file>.html`; viewers find all versions at `/reports/<name>`.

### Job + app + report sharing data
```toml
runtime = "r"
[app]
entrypoint = "app.R"           # reads /data/sales.csv, e.g. with reactivePoll on file.mtime
[[docs]]
path = "report.qmd"            # reads /data/sales.csv
[[jobs]]
name = "refresh-data"
command = ["Rscript", "jobs/refresh.R"]   # writes /data/sales.csv
schedule = "0 * * * *"
render_docs_after = true       # report always shows the newest data
[env]
SALES_FILE = "/data/sales.csv"
```

## Dependencies

**R** — prefer renv: `renv::init()` (or `renv::snapshot()` after installing what the code uses),
commit `renv.lock` plus `renv/activate.R`/`.Rprofile` if renv created them (they are ignored at
build time). The build restores the lockfile into the image with binary packages from Posit
Package Manager and installs the needed system libraries automatically. Alternative: a
`DESCRIPTION` file with `Imports:` (installed with pak). Check that every `library()`/`pkg::`
used in the deployed code is in the lockfile — `renv::dependencies()` lists them.
Packages from GitHub in renv.lock work for public repos.

**Python** — `requirements.txt` (installed with uv into the image's venv) or `pyproject.toml` +
`uv.lock` (`uv lock`). Python is 3.13; `requires-python` must allow it. The base venv already has
shiny, marimo, jupyter (nbclient/ipykernel) and pyyaml. Packages that need system libraries
(GDAL, ODBC drivers, …) need a custom Dockerfile.

## Custom Dockerfile

A `Dockerfile` in the repo root replaces the generated one. Keep the contract:
```dockerfile
FROM platform/py-base:latest          # or platform/r-base:latest
USER root
RUN apt-get update && apt-get install -y --no-install-recommends libgdal-dev && rm -rf /var/lib/apt/lists/*
COPY requirements.txt /tmp/requirements.txt
RUN uv pip install --python /opt/venv/bin/python -r /tmp/requirements.txt
COPY --chown=app:app . /app
USER app
```
