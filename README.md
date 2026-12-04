# miniHost

Self-hosted hosting for Python and R projects on one machine:

- **Scheduled jobs**: run scripts on a cron schedule or on demand, with logs, timeouts and run history.
- **Shiny apps** (R and Python): each app starts on the first visit and stops when idle.
- **Reports** (Quarto, R Markdown, Jupyter, marimo): rendered at deploy time, re-rendered on a calendar schedule you set in the UI (daily, weekly on chosen weekdays, or monthly), with previous versions kept browsable.

Each project is a Git repository with a `platform.toml` file at its root. You deploy a project from the web UI, from a webhook, or by having the platform poll the branch. Every project runs in its own Docker image. Users log in through Keycloak (single sign-on) or with local accounts. Publishers create and deploy their own projects and share them with others as viewers or co-owners.

```
Browser ──► Traefik :80 ──┬─► /           control plane (FastAPI + HTMX UI)
                          ├─► /apps/<p>/  app container   ┐ checked by the control plane
                          └─► /docs/<p>/  Caddy (static)  ┘ (forwardAuth)
```

See [docs/admin.md](docs/admin.md) for how it works and how to operate it.

Technical names still use `platform`: the `PLATFORM_*` settings, `/var/lib/platform`, the `platform.toml` manifest, Docker image and network names, and the `X-Platform-User` header. Renaming them would mean migrating data and changing deployed apps, so they stay.

## Install

You need Docker Engine with the compose plugin.

```sh
scripts/install.sh            # creates .env and /var/lib/platform, builds base images, starts the stack
docker compose exec controlplane python -m app.cli create-user <you> --admin
```

Open `https://<server>/` and log in. The install creates a local CA and certificate. Import `certs/minihost-ca.crt` into your browser, or see "HTTPS" in the admin docs for using your own certificate or putting miniHost behind an existing nginx (as on db-02: https://minihost.strigo.lab).

To log in through Keycloak, follow "Single sign-on" in [docs/admin.md](docs/admin.md#single-sign-on-keycloak).

## Add a project

1. Add a `platform.toml` to your repository; the reference is below. Working examples are in [examples/](examples/).
2. In the UI, go to **New project** and enter the repository URL. This can be HTTPS with a token, SSH with a deploy key, or a bare repository on this server, such as `/var/lib/platform/git/sales.git`.
3. Deploy. miniHost then:
   - clones the branch and validates `platform.toml`
   - builds an image
   - renders the Quarto docs
   - switches the project's jobs, docs and app to the new version

   If any step fails, the previous version stays live.

### Dependencies

| Runtime | Install step used, by the files present in the repo |
|---|---|
| R | `renv.lock` → `renv::restore()`; else `DESCRIPTION` → `pak::local_install_deps()`. System libraries are installed with pak. |
| Python | `uv.lock` + `pyproject.toml` → `uv sync --frozen`; else `pyproject.toml` → `uv sync`; else `requirements.txt` → `uv pip install` |

The base images already include Quarto, Shiny, rmarkdown/knitr (R) and Jupyter (Python). To take full control of the image, add your own `Dockerfile`. Base it on `platform/r-base` or `platform/py-base`, put the code in `/app`, and set `USER app`.

## `platform.toml` reference

```toml
runtime = "r"                      # "r" or "python" (required)

[app]                              # optional: one web app per project
entrypoint = "app.R"               # Shiny app file or directory (app.py for Python)
# command = ["streamlit", "run", "app.py", "--server.port", "3838"]   # any other web server instead
port = 3838                        # port the app listens on (default 3838)
idle_timeout = "30m"               # stop after this long without traffic
memory = "2g"
forward_access_token = false       # true: pass the viewer's Keycloak access token (see below)

[[docs]]                           # optional, repeatable: a report
path = "report.qmd"                # .qmd/.md, .Rmd (runtime r), .ipynb (executed),
                                   # marimo .py (runtime python), or a Quarto project dir
render_on_deploy = true            # false: only rendered on its schedule / by a job

[[jobs]]                           # optional, repeatable
name = "nightly-etl"               # lowercase letters, digits, dashes
command = ["Rscript", "etl.R"]     # list, or a string run with `sh -c`
schedule = "0 2 * * *"             # cron in PLATFORM_TIMEZONE; omit for manual-only jobs
timeout = "1h"                     # the run is killed after this
memory = "4g"
render_docs_after = true           # re-render and publish the docs after a successful run

[env]                              # plain (non-secret) environment variables
MODE = "production"
```

What every container of a project gets:

- the code in `/app`, as the working directory
- a persistent, shared `/data` directory. A job can write data there for the app and the docs to read.
- the `[env]` variables, plus the project's **secrets**. Secrets are set in the UI and stored encrypted.
- `PLATFORM_PROJECT`, the project name

Apps also receive the logged-in user's name in the `X-Platform-User` request header, and their
e-mail address in `X-Platform-Email` (empty if the account has none):

- R: `session$request$HTTP_X_PLATFORM_USER`, `session$request$HTTP_X_PLATFORM_EMAIL`
- Python: `session.http_conn.headers["x-platform-user"]`, `session.http_conn.headers["x-platform-email"]`

People who log in on the public site are named by their e-mail address in `X-Platform-User`.

An app with `forward_access_token = true` also gets the viewer's single sign-on access token in
`X-Platform-Access-Token`, so it can call other services as that person (for example PostgreSQL
with OAuth). It is empty for local accounts, and for every app while the server doesn't allow it.
See "Passing the viewer's access token to an app" in [docs/admin.md](docs/admin.md#passing-the-viewers-access-token-to-an-app).

- R: `session$request$HTTP_X_PLATFORM_ACCESS_TOKEN`
- Python: `session.http_conn.headers["x-platform-access-token"]`

Apps are served under `/apps/<project>/`, so use relative URLs. Shiny does this by default.

### Schedules for reports and jobs

Every `[[docs]]` entry appears under **Reports**, and every `[[jobs]]` entry under **Jobs**, on the project page. There you can:
- **Render now / Run now:** render that report on its own with fresh data, or run the job.
- **Schedule…:** pick a start day on a calendar and a time, then choose how often:
  - daily
  - weekly, on the weekdays you tick
  - monthly, on a chosen day of the month or the last day

  A live preview lists the next five runs. Times are in the timezone you pick, `PLATFORM_TIMEZONE` by default, and stay at the same local time across daylight saving changes.

A job's `schedule` cron line in `platform.toml` is its default. A schedule set in the UI replaces it, survives redeploys, and **Use the platform.toml schedule** switches back. Jobs without a cron line (manual only) can be scheduled the same way.

Each render publishes the report at `/docs/<project>/<report>/` and adds a version to its history. Viewers find the latest version and earlier ones under **Versions** on the projects page (`/reports/<project>`). The last 20 versions per report are kept.

## API and the Claude Code skill

Admins can create **API tokens** on their Account page. They're sent as `Authorization: Bearer <token>`. The JSON API at `/api/v1` covers:
- creating projects and deploying them
- deployment and run status, with incremental logs
- starting apps and reading their logs
- running jobs and reports
- secrets, viewer access and report schedules

`controlplane/app/web/routes_api.py` lists every endpoint.

The Claude Code skill `deploy-to-minihost` uses this API. It lives in [claude-skills/deploy-to-minihost](claude-skills/deploy-to-minihost/); `claude-skills/install.sh` symlinks it into `~/.claude/skills/`. It does the following:
- writes `platform.toml` and the dependency files
- pushes to `/var/lib/platform/git/<name>.git`
- creates and deploys the project
- reads the build log and fixes what failed
- checks that the app starts
- sets report schedules and secrets

Ask Claude something like "deploy this to miniHost". The skill needs a token in `~/.config/platform/token`. Its helper also works on its own:

```sh
P=~/.claude/skills/deploy-to-minihost/scripts/minihost_cli.py
$P check && $P push sales && $P ensure-project sales && $P deploy sales && $P app-check sales
```

## Development

```sh
cd controlplane
uv sync
uv run pytest                     # unit tests
cd .. && scripts/e2e_smoke.py --password <admin password>   # against a running stack
```

`scripts/oidc_smoke.py --base <url> --user <keycloak user> --password ... [--admin]` checks single sign-on: login through Keycloak, the role mapping, and logout.

`scripts/e2e_smoke.py` deploys the examples plus `scripts/fixtures/e2e-jobs` from bare repositories under `/var/lib/platform/git/`. It then checks docs, apps, jobs and access control. Pass `--restart-cmd "docker compose restart controlplane"` to also test that a running job survives a control-plane restart.

## License

MIT, see [LICENSE](LICENSE).
