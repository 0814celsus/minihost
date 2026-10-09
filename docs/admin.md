# Operating the platform

## Components

| Service | What it does |
|---|---|
| `traefik` | The only exposed port (80). Routes are set by Docker labels, so app containers get routes when they start. Every `/apps/` and `/docs/` request is first checked by `GET controlplane:8000/auth/verify` (forwardAuth). |
| `controlplane` | FastAPI app and UI. Holds the SQLite database. Builds images, runs jobs and renders, starts and stops apps. It talks to the host Docker daemon through `/var/run/docker.sock`. |
| `static` | Caddy, which serves rendered Quarto output from `/var/lib/platform/sites` (read-only). |

The control plane creates project containers as siblings on the `platform` network. They are labelled `platform.kind=app|job|render` and `platform.project=<name>`.

## Where state lives

All state lives under `/var/lib/platform`. This path must be the same on the host and inside the control plane, because sibling containers bind-mount from it.

| Path | Contents |
|---|---|
| `db/platform.sqlite` | Users, projects, deployments, jobs, runs, encrypted secrets |
| `data/<project>/` | Each project's persistent `/data`. **Kept when a project is deleted.** |
| `sites/<project>/releases/<id>/<report>/`, `current →` | Published reports, one folder per report. `current` is swapped atomically on publish. The last 5 releases are kept. |
| `sites/<project>/history/<report>/<time>/` | Previous versions of each report (`PLATFORM_KEEP_REPORT_VERSIONS`, default 20) |
| `logs/deployments/`, `logs/runs/` | Build and run logs (the last 50 runs per job are kept) |
| `logs/apps/<project>/` | App container logs, saved whenever an app stops (the last 20 are kept) |
| `git/` | Convenient place for bare repositories you push to over SSH |

`.env` in the repository root holds `PLATFORM_SECRET_KEY`. It signs session cookies, and secrets and git credentials are encrypted with it. **Back it up together with the database.** If you lose it, you have to re-enter secrets and credentials. If you change it, every user is logged out.

## How the moving parts work

### Deployments
A deployment runs these steps:
1. Shallow-clone the branch.
2. Validate `platform.toml`.
3. Build `platform/<project>:<sha>-d<id>` with BuildKit, using the generated or the repo's Dockerfile.
4. Render docs that have `render_on_deploy` into a new release.
5. Switch over: set the current deployment, sync jobs and schedules, publish docs, and restart the app if it was running.

The project stays on its previous version unless steps 1–4 all succeed. The images of the last 5 successful deployments are kept. To roll back, open **Roll back to this** in the deployments table. Docs are re-rendered if that version's release was pruned.

These trigger a deployment:
- the **Deploy latest** button
- the webhook `POST /hooks/deploy/<project>`, authenticated by GitHub/Gitea signature, GitLab token or `X-Platform-Token`. The project page shows a ready-made `post-receive` hook.
- polling, which runs `git ls-remote` every N minutes. It's set per project; use it when the Git host can't reach this server.

### Jobs
Jobs run in `docker run` containers using the live deployment's image. A job never overlaps with itself: if a run is still active, the next scheduled run is skipped. Up to `PLATFORM_MAX_CONCURRENT_JOBS` runs at once. Each run ends in one of three statuses:
- `success`
- `failed`: non-zero exit code, with the code recorded
- `timed_out`: the container was killed

Restarting the control plane doesn't kill running jobs. The new process re-attaches to their containers and records the result. Runs whose container vanished are marked failed.

### Reports

There is one report per `[[docs]]` entry. The command that renders it depends on the file type:

| Type | Command (inside the project image) |
|---|---|
| `.qmd`, `.md`, Quarto project dir | `quarto render` |
| `.ipynb` | `quarto render --execute` (the notebook is run on every render) |
| `.Rmd` | `rmarkdown::render()` (R projects only) |
| marimo `.py` | `marimo export html --no-include-code` (Python projects only). Interactive widgets load marimo's assets from the jsDelivr CDN, so viewers need internet access. |

A render starts from the live release, re-renders only the requested reports, carries the others over, and then swaps `current`. A scheduled report therefore never touches the other reports. These trigger a render:
- **Deploy:** reports with `render_on_deploy`.
- **Schedule or "Render now":** a single report.
- **Job:** all reports, after a `[[jobs]]` entry with `render_docs_after` succeeds.

Every render saves a version into the report's history.

Schedules set in the UI, for reports and for jobs, are stored in the database, not in `platform.toml`, so they survive redeploys. A job's UI schedule replaces the `schedule` cron line from `platform.toml` until it is removed. If the job itself is removed from `platform.toml`, its UI schedule goes with it, and the deployment log says so. If a report is removed from `platform.toml`, its schedule pauses and the report is flagged on the project page. Remove the schedule there, or add the report back. Scheduled renders appear as runs with logs, like jobs. Failures are e-mailed if SMTP is configured. A render that is still running when the control plane restarts is marked failed. Run it again with "Render now".

### Apps
These steps cover the full lifecycle of an app:
1. `/apps/<p>/` reaches the control plane only while the app has no healthy container. The control plane then starts the container and shows a "Starting…" page that reloads once the app is up.
2. The container has a TCP healthcheck. Traefik only routes to it once it reports healthy.
3. Every minute the reaper stops apps that have been idle for longer than `idle_timeout`. An app is idle when it has had no page loads through forwardAuth and less than 4 KB of network traffic per minute (that much is background noise and websocket pings).
4. When an app is stopped, its logs are saved to `logs/apps/<p>/`.
5. If more than `PLATFORM_MAX_RUNNING_APPS` apps want to run, the least recently used app is stopped.

A browser tab left open past the timeout shows Shiny's "disconnected" message, and reloading wakes the app.

## Users and access

People log in with single sign-on (see the next section) or with a local account. There are two roles:
- **Admins** see and manage everything.
- **Viewers** see a project if its visibility is "every logged-in user" or if they're granted access on the project page. Viewers can open apps and docs only. They can't see jobs, logs or settings.

Manage users in the UI under **Users**. From the CLI:

```sh
docker compose exec controlplane python -m app.cli create-user alice           # prompts for a password
docker compose exec controlplane python -m app.cli create-user bob --admin
docker compose exec controlplane python -m app.cli set-password alice
```

Changing a password logs out that user's other sessions.

**API tokens** (Account page, admins only, 30/90/365 days or no expiry) carry the admin rights of the user who created them. Only a hash is stored. Revoke tokens you no longer use; the list shows when each was last used. For SSO admins, the admin flag is the one from their last login. From the CLI: `docker compose exec controlplane python -m app.cli create-token <admin> <name> --days 90`.

## Single sign-on (Keycloak)

Users log in with their Keycloak account. Keycloak decides who is an **admin**; everyone else who can log in is a **viewer**. Which projects a viewer sees is still set on each project page. Single sign-on users appear in the list there after their first login.

### 1. Create the client in Keycloak

In your realm, go to **Clients → Create client**:

| Setting | Value |
|---|---|
| Client type | OpenID Connect |
| Client ID | `platform` |
| Client authentication | **On** (confidential client) |
| Authentication flow | Standard flow only |
| Valid redirect URIs | `http://<platform-host>/auth/oidc/callback` |
| Valid post logout redirect URIs | `http://<platform-host>/login*` |
| Web origins | `+` |

Then:
- Under **Advanced**, set **Proof Key for Code Exchange Code Challenge Method** to `S256`.
- Copy the secret from the **Credentials** tab.

### 2. Decide who is an admin

Create a realm role `platform-admin`, and assign it to your admins (directly or through a group). Any of these also works:
- a client role `platform-admin` on the `platform` client
- a group named `platform-admin`, if you add a "Group Membership" mapper to the client

Keycloak's default `roles` client scope already puts roles into the access token, which is where the platform reads them. Admin status is updated at every login, so removing the role demotes the user the next time they log in.

### 3. Configure the platform

Add to `.env`, then run `docker compose up -d`:

```sh
PLATFORM_OIDC_ISSUER=https://keycloak.example.com/realms/<realm>
PLATFORM_OIDC_CLIENT_ID=platform
PLATFORM_OIDC_CLIENT_SECRET=<secret from the Credentials tab>
PLATFORM_LOCAL_LOGIN=admins     # optional: only local admins may use a password (break-glass)
```

The issuer URL must be reachable from users' browsers **and** from the control-plane container. Use the same hostname for both, because Keycloak puts it into the tokens.

Check the setup with a real account:

```sh
scripts/oidc_smoke.py --base http://<platform-host> --user <keycloak user> --password '...' --admin
```

### How it behaves

- **Login page:** shows "Log in with Keycloak". The local password form sits below it under "Local account".
- **Returning users:** a browser that used single sign-on before goes straight to Keycloak. If the Keycloak session is still alive, the user is logged in without typing anything. To reach the local form anyway, open `/login?local=1`.
- **Session length:** sessions last `PLATFORM_OIDC_SESSION_HOURS` (12 by default) and are then renewed through Keycloak. A user you disable in Keycloak therefore loses access within that time. To cut someone off immediately, delete them on the Users page; they're re-created only if Keycloak still lets them log in.
- **Logout:** logging out also ends the Keycloak session.
- **Name clashes:** a Keycloak username that matches an existing *local* account is refused, so nobody can take over a local admin through Keycloak. Rename or delete the local account to allow it.
- **Passwords:** single sign-on users have no platform password. Password resets and the admin toggle don't apply to them.
- **Break-glass:** keep at least one local admin, so you can still get in if Keycloak is down. Local login is restricted (`PLATFORM_LOCAL_LOGIN`) only while single sign-on is configured, so a broken OIDC setup can't lock you out.

## Configuration (`.env`)

| Variable | Default | |
|---|---|---|
| `PLATFORM_SECRET_KEY` | – | required; generated by `scripts/install.sh` |
| `PLATFORM_TIMEZONE` | `UTC` | default timezone for report schedules and `[[jobs]]` cron schedules (set to `Europe/Vienna` here) |
| `PLATFORM_KEEP_REPORT_VERSIONS` | `20` | previous versions kept per report |
| `PLATFORM_HTTP_PORT` | `80` | host port (read by docker compose) |
| `PLATFORM_MAX_RUNNING_APPS` | `10` | |
| `PLATFORM_DEFAULT_IDLE_TIMEOUT` | `30m` | used when `[app]` has no `idle_timeout` |
| `PLATFORM_MAX_CONCURRENT_JOBS` / `_BUILDS` | `4` / `2` | |
| `PLATFORM_APP_CPUS` / `PLATFORM_JOB_CPUS` | `2` / `4` | CPU limit per container |
| `PLATFORM_DEFAULT_APP_MEMORY` / `_JOB_MEMORY` | `2g` / `4g` | |
| `PLATFORM_COOKIE_SECURE` | `false` | set to `true` if you put HTTPS in front |
| `PLATFORM_OIDC_ISSUER`, `_CLIENT_ID`, `_CLIENT_SECRET` | –, `platform`, – | single sign-on; off while the issuer is unset |
| `PLATFORM_OIDC_ADMIN_ROLE` | `platform-admin` | Keycloak role or group that makes a user an admin |
| `PLATFORM_OIDC_SESSION_HOURS` | `12` | how long a single sign-on session lasts before Keycloak is asked again |
| `PLATFORM_LOCAL_LOGIN` | `all` | `all`, `admins` or `off`; applies only while single sign-on is configured |
| `PLATFORM_PUBLIC_URL` | – | the URL users open, if it differs from the `Host` header the platform sees |
| `PLATFORM_SMTP_*`, `PLATFORM_NOTIFY_EMAIL` | – | e-mail on failed jobs and deployments |

Apply changes with `docker compose up -d`.

## Routine tasks

- **Update the platform:** `git pull && docker compose up -d --build`. Running jobs re-attach after the restart.
- **Update R or Python or Quarto:** edit `base-images/*/Dockerfile`, run `base-images/build.sh`, then redeploy the projects.
- **Back up:** `scripts/backup.sh` writes `/var/lib/platform/backups/platform-<time>.tar.gz`, containing a consistent SQLite snapshot plus `data/` and `sites/`. Schedule it with cron on the host and copy the tarballs and `.env` off the machine.
- **Free disk space:** old project images are pruned automatically. The BuildKit cache is not, so run `docker builder prune --filter until=168h` now and then.
- **Look at logs:** `docker compose logs -f controlplane`. Traefik's access log: `docker compose logs -f traefik`.

## Security notes

- **HTTP only.** The stack is meant for a VPN or internal network. Passwords, session cookies and the OIDC login redirect travel unencrypted. Keycloak itself should be served over HTTPS. To expose it more widely, put TLS in front: Tailscale HTTPS, or a Traefik `websecure` entrypoint with certificates. Then set `PLATFORM_COOKIE_SECURE=true`.
- **The control plane is root on the host**, because it has the Docker socket. Protect the admin accounts accordingly.
- **Project code is trusted code.** Apps and docs are served from the same origin as the control plane, so JavaScript in a deployed app runs with the visiting user's session. Only deploy code you trust. Viewers can't deploy.
- Project containers run as an unprivileged user (uid 10001) with memory and CPU limits. They can reach the network, including other containers on the `platform` network.
- forwardAuth denies any path it doesn't recognise, and rejects path tricks such as `..` and encoded slashes. A project that doesn't exist looks the same to viewers as a project they can't access.
