---
name: deploy-to-minihost
description: Deploy Python or R projects to miniHost, Christoph's self-hosted platform at https://minihost.strigo.lab (on db-02) — Shiny apps (R or Python), scheduled scripts/ETL jobs, and reports (Quarto, R Markdown, Jupyter, marimo). Writes platform.toml and dependency files, pushes to miniHost's git repo, creates the project, deploys, reads the build log and fixes errors, checks the app starts, and sets job/report schedules, secrets and viewer access. Use this whenever the user wants to deploy, publish, host, ship, put online, redeploy or update something on miniHost / "the platform" / db-02, schedule a script or report to run there, or share a Shiny app or report with colleagues — even if they don't say "deploy".
---

# Deploy to miniHost

miniHost (also called "the platform") runs each project — one git repo — in its own Docker image built from a
`platform.toml` at the repo root. A project can have one web **app**, any number of **reports**
(rendered to HTML and published with version history) and **jobs** (scripts on a cron schedule).
Everything of a project shares a persistent `/data` folder.

All miniHost actions go through the bundled helper (stdlib Python, no installs needed):

```bash
P="python3 ~/.claude/skills/deploy-to-minihost/scripts/minihost_cli.py"
```

Read `references/platform-toml.md` before writing or changing a platform.toml, and
`references/troubleshooting.md` when something fails.

## 1. Check access

Run `$P whoami`. If it reports no token or HTTP 401, stop and tell the user to create a token
in miniHost (Account → API tokens) and save it with
`mkdir -p ~/.config/platform && echo '<token>' > ~/.config/platform/token && chmod 600 ~/.config/platform/token`.
Don't try to work around a missing token.

## 2. Understand what to deploy

Look at the repo before asking anything: language, entry points, notebooks/reports, scripts,
how data gets in, which packages are imported, any existing `platform.toml`, `renv.lock`,
`requirements.txt`, `pyproject.toml`. Map what you find:

| In the repo | In platform.toml |
|---|---|
| Shiny app (`app.R`, `ui.R`+`server.R`, `app.py` with `App(...)`) | `[app]` with `entrypoint` |
| other web app (Dash, FastAPI, plumber) | `[app]` with `command` + `port` |
| `.qmd`, `.Rmd`, `.ipynb`, marimo notebook meant to be read by others | `[[docs]]` |
| script that should run regularly (fetch data, ETL, emails) | `[[jobs]]` with a cron `schedule` |

Ask the user only what you can't infer, in one go — typically: which scripts should run and how
often, which notebooks are meant to be published, and who should see the result. Sensible
defaults otherwise: project name = repo folder name in lowercase-with-dashes; visibility
`restricted` (only admins + granted viewers); reports render on deploy.

A project has one runtime. If the repo mixes R and Python deliverables, propose two projects
(e.g. `sales-r` and `sales-py`) rather than forcing it.

If `platform.toml` already exists, treat it as the user's intent: keep it, just verify and deploy.

## 3. Make the project deployable

- **platform.toml** — write it from the reference. Keep it minimal; defaults are fine.
- **Dependencies** — the image only has what the dependency files declare (plus a few base
  packages). For R: keep an existing `renv.lock` (update it with `renv::snapshot()` if code uses
  packages it lacks); otherwise write a `DESCRIPTION` with an `Imports:` list of every package the
  deployed code loads — it's simpler than creating a lockfile and needs no local installs. For
  Python: `requirements.txt` listing imported third-party packages (or keep `pyproject.toml` +
  `uv.lock` and re-lock with `uv lock`). Scan the code's imports so nothing is missed: a missing
  package only shows up after a full build, which costs minutes.
- **Paths** — code runs in `/app`; persistent or job-produced data belongs in `/data`. Replace
  absolute local paths (`/home/…`, `C:\…`) with paths relative to the repo or `/data`, ideally via
  an env var with a default (`Sys.getenv("DATA_DIR", "/data")`).
- **Reports** render at deploy, before any job has filled `/data`: make them show a friendly
  "no data yet" instead of crashing, or set `render_on_deploy = false` and let a job render them
  (`render_docs_after = true`).
- **Secrets** (passwords, API keys, DB URLs) never go into the repo. Read them from environment
  variables in the code. After the project exists, set them with
  `printf %s "$VALUE" | $P secret set NAME KEY` — ask the user for the values, or ask them to run
  that command themselves if they prefer not to paste secrets into the chat. Make sure `.env`,
  `.Renviron` and similar are in `.gitignore`.
- **Large data files** don't belong in git. If the data is produced by a script, make it a job
  writing to `/data`. If it's a one-off file, tell the user it can be copied on db-02 to
  `/var/lib/platform/data/<name>/` (needs `sudo`, owner uid 10001).

Then run `$P check` in the repo. It validates platform.toml against the platform, checks that
referenced files exist and are committed, and warns about missing dependency files, uncommitted
changes and committed secrets. Fix every `problem:` line; read the `warning:` lines and fix what applies.

## 4. Commit, push, create, deploy

```bash
git add <the files that belong to the deployment> && git commit -m "Deploy to platform: …"
$P push NAME                 # creates /var/lib/platform/git/NAME.git if needed, pushes HEAD → main
$P ensure-project NAME --description "…" [--visibility all_users]   # no-op if it exists
$P deploy NAME               # waits; prints progress, then URLs or a log excerpt
```

Commit only what the deployment needs; leave unrelated work-in-progress alone (stash it or ask).
The push goes to a separate `platform` remote, so the repo's own `origin` is untouched. If the
repo isn't a git repo yet, `git init -b main` first.

A deploy takes ~10 s for small Python projects and a few minutes the first time an R project
installs packages (later builds are cached). Let it run.

## 5. When the deploy fails

The output names the failing phase and shows the relevant log lines; the full log path is printed
too. Find the cause in `references/troubleshooting.md`, fix it in the repo, commit, push and
deploy again. The previous version stays live meanwhile, so iterating is safe. If the same error
survives two honest attempts, or the fix needs something only the user knows (credentials, data,
intent), stop and explain what you found.

## 6. Verify

- **App**: `$P app-check NAME` — starts the app and waits until it is healthy; on failure it prints
  the app's log. A healthy port doesn't prove the UI works, so mention anything you couldn't check.
- **Reports**: rendered during the deploy (they failed the deploy otherwise). `$P run NAME report.qmd`
  renders one now.
- **Schedules** for reports and jobs: `$P schedule NAME TARGET --weekly mon,thu --at 06:00
  [--start 2026-11-02] [--tz Europe/Vienna]` (or `--daily`, or `--monthly 1|…|31|last`; minutes
  in 15-minute steps; the platform timezone is Europe/Vienna). TARGET is a report path or a job
  name. For a job this calendar schedule replaces its `schedule` cron line from platform.toml until
  `$P unschedule NAME JOB` removes it again. Use whichever the user finds natural: a cron line in
  platform.toml is versioned with the code; a calendar schedule is easy to read and change later
  in the UI.
- **Jobs**: offer to run a job once with `$P run NAME JOB`. Ask first if the job has side effects
  outside the platform (sends emails, writes to databases, calls paid APIs).
- **Sharing**: `$P share NAME WHO [--coowner]` with a Keycloak username or e-mail. People who
  haven't logged in yet are invited and get access at their first login. Viewers open the app and
  reports; co-owners can also run jobs, schedule and share. `--visibility all_users` on create (or
  the project page) shares with every logged-in user. The person who creates a project owns it.

`$P status NAME` summarises the live version, URLs, app state, jobs, reports and schedules.

## 7. Report back

Tell the user concisely: what is live (commit), the URLs (app `/apps/NAME/`, reports via
`/reports/NAME`, manage page `/projects/NAME`), what runs when (jobs and report schedules with the
next run), which secrets are set, who it is shared with, and anything they still need to do
(provide a secret, share it, copy data). Mention fixes you made to their code.

## Redeploying

For an existing project: commit the change, `$P push NAME`, `$P deploy NAME`, verify as above.
Report schedules, secrets and viewer access are stored on the platform and survive redeploys.
