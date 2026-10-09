# Troubleshooting failed deployments, apps and runs

Read the log excerpt `$P` (minihost_cli.py) prints first; the full log path is printed too (grep it).
The deployment log has these phases, each announced by a `[miniHost]` line: cloning →
platform.toml → building image → rendering reports → live. Failure in a phase means:

| Symptom (log / error) | Cause | Fix |
|---|---|---|
| `platform.toml not found in repository root` | not committed, or wrong directory pushed | commit it; `$P push` pushes `HEAD` of the repo in DIR |
| `... does not exist in the repo` | file exists locally but isn't committed | `git add` + commit, push again |
| `Remote branch main not found` | pushed another branch | `$P push NAME --branch <b>` and make the project use that branch, or push to main |
| `renv::restore` errors, `failed to retrieve package 'x@1.2.3'` | version not on PPM / lockfile from another R version | `renv::update()` / `renv::snapshot()` locally, or remove the record; R in the image is 4.5 |
| `there is no package called 'x'` (render, job or app log) | package missing from renv.lock / DESCRIPTION | add it (`renv::snapshot()` after `renv::install("x")`) |
| `ModuleNotFoundError: No module named 'x'` | missing from requirements.txt / pyproject | add it; for uv: `uv add x` then commit `uv.lock` |
| `No solution found when resolving dependencies` / `requires-python` | needs another Python | the image has Python 3.13; relax `requires-python` or pin compatible versions |
| `error: ... failed to build` for a Python package | needs system libraries | custom Dockerfile with `apt-get install` (see platform-toml.md) |
| `rendering failed (exit code 1)` + Quarto `Jupyter kernel 'python3' not found` / ipykernel errors | Python report in an R project, or missing `jupyter: python3` | use runtime python, add `jupyter: python3` to the .qmd front matter |
| render error reading `/data/...` | report rendered at deploy before the job ever ran | make the report handle missing data, or `render_on_deploy = false` and render after the job (`render_docs_after = true`) |
| `rendering failed (timed out)` | render > 1h | speed up / cache, or move heavy work into a job that writes `/data` |
| `R Markdown (...) needs runtime = "r"` / `marimo notebooks ... need runtime = "python"` | mixed languages | split into two projects (one per runtime) |
| `is a .py file but not a marimo notebook` | plain script listed as report | list it as a `[[jobs]]` command instead, or convert to marimo |
| `A project called x already exists` (409) | name taken | use `status` to check it is the same project, or pick another name |
| HTTP 401 | token missing/expired/revoked | new token on the Account page, save to `~/.config/platform/token` |
| HTTP 403 `needs the publisher role` / `Deploying needs …` | the token's user isn't a publisher or doesn't own the project | ask an admin for the Keycloak role `platform-publisher`, or to be made co-owner |
| HTTP 404 for a project that exists | the token's user has no access to it | ask the owner to share it (`share … --coowner`) |
| `CERTIFICATE_VERIFY_FAILED` | miniHost's local CA isn't trusted on this machine | copy `certs/minihost-ca.crt` from db-02 to `~/.config/platform/ca.crt` |

## App starts but isn't healthy (`app-check` FAILED)

`app-check` prints the app's own log. Typical causes:
- **Crash on startup**: read the R/Python traceback (missing package, missing `/data` file,
  missing secret/env var). Fix and redeploy.
- **Listens on the wrong address/port** (custom `command`): must bind `0.0.0.0` and `port`.
  The health check only tests that the port accepts TCP connections.
- **Slow start** (> 3 min, e.g. loading big data at startup): load lazily, or precompute in a job.
- **Works at `/` locally but 404s on assets**: the app uses absolute URLs; make them relative or
  configure the framework's base path `/apps/<name>/`.
- **Memory**: an app killed with exit code 137 needs more `memory` in `[app]`.

## Job runs

`$P run NAME JOB` prints the excerpt on failure. `timed_out` → raise `timeout`;
exit code 137 → raise `memory`. Jobs see secrets and `[env]`; data must go to `/data`.

## When to stop and ask the user

- The fix needs credentials, data files, or a decision about what the app should do.
- The same error persists after two fix attempts — show the excerpt and your diagnosis.
- Anything that would delete projects, rewrite git history (`--force`), or change other projects.
