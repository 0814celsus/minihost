# Operating miniHost

## Components

| Service | What it does |
|---|---|
| `traefik` | The only exposed port (80). Routes are set by Docker labels, so app containers get routes when they start. Every `/apps/` and `/docs/` request is first checked by `GET controlplane:8000/auth/verify` (forwardAuth). |
| `controlplane` | FastAPI app and UI. Holds the SQLite database. Builds images, runs jobs and renders, starts and stops apps. It talks to the host Docker daemon through `/var/run/docker.sock`. |
| `static` | Caddy, which serves rendered Quarto output from `/var/lib/platform/sites` (read-only). |

The control plane creates project containers as siblings on the `platform` network. (The one in Go uses `platform-apps`, where no container can reach another; its Traefik is on the host's network.) They are labelled `platform.kind=app|job|render` and `platform.project=<name>`.

## Where state lives

All state lives under `/var/lib/platform`. This path must be the same on the host and inside the control plane, because sibling containers bind-mount from it.

| Path | Contents |
|---|---|
| `db/platform.sqlite` | Users, projects, deployments, jobs, runs, encrypted secrets, encrypted access tokens of SSO sessions (only with `PLATFORM_FORWARD_ACCESS_TOKENS`) |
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

People log in with single sign-on (see the next section) or with a local account.

**Global roles:**
- **Admin**: manages everything, including users. Set by the Keycloak role `platform-admin`, or on the Users page for local accounts.
- **Publisher**: may create projects and deploy the ones they own or co-own. Set by the Keycloak role `platform-publisher`, or on the Users page for local accounts.
- **Everyone else**: sees what is shared with them.

**Per project:** whoever creates a project is its **owner**. Owners and co-owners share it on the project page under **Sharing**. When a project is shared, the person gets one of two roles:

| | Viewer | Co-owner | Owner |
|---|---|---|---|
| Open the app and reports | ✓ | ✓ | ✓ |
| Manage page: run jobs, render reports, schedules, secrets, start/stop the app, logs | | ✓ | ✓ |
| Share, change roles, choose "only these people" vs "every logged-in user" | | ✓ | ✓ |
| Deploy, roll back, change the git source (needs the publisher role as well) | | ✓ | ✓ |
| Delete the project (needs the publisher role as well) | | | ✓ |

How the sharing box works:
- **Finding people:** it searches the Keycloak realm as you type (see step 4 under "Single sign-on") and local accounts.
- **People who haven't logged in yet:** sharing with them creates an **invite**, which turns into access at their first login. Invites are matched on the username or e-mail address, ignoring case.
- **Admins:** can change a project's owner. The previous owner stays on as co-owner.
- **Older projects:** projects created before ownership existed have no owner, and admins manage them.

Every project page says what *you* are on that project ("you are the owner").

Manage users in the UI under **Users**. From the CLI:

```sh
docker compose exec controlplane python -m app.cli create-user alice           # prompts for a password
docker compose exec controlplane python -m app.cli create-user bob --admin
docker compose exec controlplane python -m app.cli set-password alice
```

Changing a password logs out that user's other sessions.

**API tokens** (Account page, for admins and publishers, 30/90/365 days or no expiry) act with the rights of the user who created them. A publisher's token only reaches that publisher's own and co-owned projects. Only a hash is stored. Revoke tokens you no longer use; the list shows when each was last used. For SSO users, admin and publisher roles are the ones from their last login. From the CLI: `docker compose exec controlplane python -m app.cli create-token <user> <name> --days 90`.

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
| Valid redirect URIs | `http://<minihost-host>/auth/oidc/callback` |
| Valid post logout redirect URIs | `http://<minihost-host>/login*` |
| Web origins | `+` |

Then:
- Under **Advanced**, set **Proof Key for Code Exchange Code Challenge Method** to `S256`.
- Copy the secret from the **Credentials** tab.

### 2. Decide who is an admin

Create a realm role `platform-admin`, and assign it to your admins (directly or through a group). Any of these also works:
- a client role `platform-admin` on the `platform` client
- a group named `platform-admin`, if you add a "Group Membership" mapper to the client

Keycloak's default `roles` client scope already puts roles into the access token, which is where miniHost reads them. Admin status is updated at every login, so removing the role demotes the user the next time they log in.

### 3. Configure miniHost (and optionally publishers)

Create a realm role `platform-publisher` too, for people who should deploy their own projects.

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
scripts/oidc_smoke.py --base http://<minihost-host> --user <keycloak user> --password '...' --admin
```

### 4. Optional: realm search when sharing

To search all realm users in the sharing box (not just people who have already logged in), give the client's service account read access to users:
1. Open **Clients → platform → Service account roles → Assign role**.
2. Filter by clients and pick **realm-management / view-users**. "Service accounts roles" must be on in the client's settings.

Without it, owners type the exact username or e-mail, and the project page says so.

### How it behaves

- **Login page:** shows "Log in with Keycloak". The local password form sits below it under "Local account".
- **Returning users:** a browser that used single sign-on before goes straight to Keycloak. If the Keycloak session is still alive, the user is logged in without typing anything. To reach the local form anyway, open `/login?local=1`.
- **Session length:** sessions last `PLATFORM_OIDC_SESSION_HOURS` (12 by default) and are then renewed through Keycloak. A user you disable in Keycloak therefore loses access within that time. To cut someone off immediately, delete them on the Users page; they're re-created only if Keycloak still lets them log in.
- **Logout:** logging out also ends the Keycloak session.
- **Name clashes:** a Keycloak username that matches an existing *local* account is refused, so nobody can take over a local admin through Keycloak. Rename or delete the local account to allow it.
- **Passwords:** single sign-on users have no miniHost password. Password resets and the admin toggle don't apply to them.
- **Break-glass:** keep at least one local admin, so you can still get in if Keycloak is down. Local login is restricted (`PLATFORM_LOCAL_LOGIN`) only while single sign-on is configured, so a broken OIDC setup can't lock you out.

### Passing the viewer's access token to an app

An app can call other services **as the person viewing it**, for example a PostgreSQL
database that accepts Keycloak tokens (OAuth) and filters rows by the token's claims. For that,
miniHost passes the viewer's Keycloak access token to the app in the `X-Platform-Access-Token`
request header. It needs both of these:

- **The server allows it:** `PLATFORM_FORWARD_ACCESS_TOKENS=true` in `.env`. miniHost then
  keeps the access and refresh token of every single sign-on login, encrypted in the database.
  The session cookie only holds a random id. Logout deletes them, and those of expired sessions
  are removed at the next login.
- **The app asks for it:** `forward_access_token = true` under `[app]` in `platform.toml`. Every
  other app gets the header empty, so it can't be faked from the browser either. The project
  page shows "gets each viewer's access token" for such an app.

How it behaves:
- **Fresh tokens:** Keycloak access tokens last 5 minutes by default. When the stored token is
  about to expire, forwardAuth renews it with the refresh token, so every request gets a valid one.
- **Read it at the start of the Shiny session.** Shiny reads the headers once, from the request
  that opens the session (R: `session$request$HTTP_X_PLATFORM_ACCESS_TOKEN`, Python:
  `session.http_conn.headers["x-platform-access-token"]`). Use it right away, e.g. to open a
  database connection. A connection stays open after the token expires; a new one needs a fresh
  token, which the next page load brings.
- **Keycloak session over:** when Keycloak refuses the refresh token (its session ended, by
  default after 30 minutes idle), opening the app sends the browser through the login again.
  Requests that aren't page loads, such as websockets, pass with an empty header.
- **Older logins:** a session from before the setting was switched on has no token. The first
  visit to such an app logs in again, silently while the Keycloak session is alive.
- **Local accounts** have no token: the header is empty.
- **Public site:** people from the internet get a token of the public realm.

**Keycloak:** the token is the one issued to miniHost's own client (`PLATFORM_OIDC_CLIENT_ID`).
The service that receives it usually checks its audience and needs claims miniHost doesn't.
Add those to the client's tokens with a client scope: in the realm, under **Client scopes**,
create one (e.g. `postgres`) with these mappers, then add it to the miniHost client as a
**Default** scope:
- **Audience:** included client audience = the service's client (e.g. `postgres-validator`),
  "Add to access token" on.
- **Group Membership** (claim `groups`, full group path) or **User Attribute** mappers for
  whatever the service reads.

Check the result with the client's **Client scopes → Evaluate** tab: pick a user and look at the
generated access token.

**One audience only.** Keycloak's default `roles` scope also adds `account` to the audience of
nearly every token ("audience resolve", because users have the `account` client roles). For a
token with several audiences, some services also require `azp` (the client the token was issued
to) to be their own client. A token issued to miniHost never passes that; `pg_oauth_keycloak`
is such a service. Then make miniHost's tokens single-audience: on the miniHost client, remove
the default scope `roles` and add a **User Realm Role** mapper to its dedicated scope (claim
`realm_access.roles`, multivalued, in the access token, ID token and userinfo). Realm roles and
groups, which miniHost reads for admins and publishers, stay in the token. If you use *client*
roles of the miniHost client for that, add a **User Client Role** mapper for it too.

## Host names for apps and reports

Apps and reports run project code in the viewer's browser. If they are all on miniHost's own host
name, the browser can't tell them apart: a script in an app can do everything on miniHost that the
person looking at it can do, and read what that person sees in other apps. With a host name per
project the browser keeps them apart (control plane in Go only):

```
PLATFORM_PUBLIC_URL=https://minihost.example.org
PLATFORM_APPS_URL=https://*.apps.example.org
```

- The `*` stands for the project: `https://sales.apps.example.org/apps/sales/` and
  `/docs/sales/`. The paths stay the same, and old links on miniHost's host name lead there.
- Nobody logs in twice. The first click on an app goes through miniHost, which hands over a
  session that opens this one project only. The next click renews it, at the latest after 12 hours.
  Logging out ends all of them.
- Everything else (project pages, the API, webhooks) stays on miniHost's host name and answers
  404 on the others.
- Pages can link to apps and reports of other projects, but not load anything from them, send
  forms there or show them in a frame. This also holds for other web sites of your domain.

The setting needs a DNS entry and a certificate for `*.apps.example.org`, and a reverse proxy in
front has to pass these names on like miniHost's own, with the original `Host`. Nothing changes in
Keycloak. To switch it off, remove `PLATFORM_APPS_URL`.

The public site (below) has the same setting, `PLATFORM_PUBLIC_APPS_URL`. It needs names of its own,
with a certificate that browsers outside trust.

**With FreeIPA** for DNS and certificates, and nginx on this host:

```sh
kinit admin
scripts/ipa-apps-host.sh apps.example.org 192.0.2.10    # DNS entry, certificate profile, permission
kdestroy

sudo mkdir -p /etc/nginx/ssl/minihost-apps
sudo ipa-getcert request -f /etc/nginx/ssl/minihost-apps/server.crt -k /etc/nginx/ssl/minihost-apps/server.key \
  -T minihostApps -K HTTP/apps.example.org -N CN=apps.example.org -D apps.example.org \
  -C 'systemctl reload nginx' -w -v
```

certmonger renews the certificate by itself. Then copy miniHost's nginx site, with
`server_name *.apps.example.org;` and this certificate.

## Public site (people from the internet)

miniHost can answer on a second host name for people outside your network, e.g.
`https://portal.example.org`. It is meant to sit behind a reverse proxy that exposes
only that host name to the internet. The public site:

- **logs people in through its own OIDC issuer**, normally a separate Keycloak realm. Those
  people become users with the login type "internet". They are always viewers: roles or
  groups in their token are ignored, and they can't be co-owners.
- **serves only what a viewer needs:** the project list, `/apps/<p>/`, `/docs/<p>/`,
  `/reports/<p>`, the app status/start calls, login and logout. Everything else (admin
  pages, project settings, the API, webhooks, the local password login) answers 404. Let
  the reverse proxy allow the same paths, so there are two layers.
- **only shows projects an admin has switched on.** On the project page, the Sharing card
  has a checkbox "Reachable from the internet" (admins only). Without it, people from the
  internet can neither be added nor open the project. Switching it off keeps their shares
  but locks them out.
- **needs an explicit share per person.** "Every logged-in user" never includes people from
  the internet. Add them on the Sharing card by picking a search result marked "internet", or
  by typing `extern:` followed by their e-mail address (`extern:ann@example.org`; the API
  uses the same form in `PUT /api/v1/projects/<p>/access/<who>`). Someone who hasn't logged
  in yet gets an invite. It is claimed only by a person from the internet whose e-mail
  address Keycloak has verified. An internal account with the same e-mail address is a
  different person and never gets that share (and vice versa).
- **keeps sessions apart:** a session belongs to the site it was created on, and people
  from the internet can only use the public site. Sessions there last
  `PLATFORM_PUBLIC_OIDC_SESSION_HOURS` (2 by default).

Configuration:
```
PLATFORM_PUBLIC_SITE_URL=https://portal.example.org
PLATFORM_PUBLIC_OIDC_ISSUER=https://sso.example.org/realms/extern
PLATFORM_PUBLIC_OIDC_CLIENT_ID=minihost
PLATFORM_PUBLIC_OIDC_CLIENT_SECRET=<secret of that client>
# optional: the realm's admin API for the sharing search, if the public Keycloak
# host name doesn't serve /admin (the service account needs view-users)
PLATFORM_PUBLIC_OIDC_ADMIN_URL=https://keycloak.internal:8443/admin/realms/extern
```
The Keycloak client needs the redirect URI `<public site>/auth/oidc/callback` and the
post-logout redirect URI `<public site>/login*`. The control plane must be able to reach the
issuer URL itself (discovery, token endpoint).

Every app shared this way receives the person's e-mail address in `X-Platform-User` (and in
`X-Platform-Email`, which internal users get too). If the app shows personal data, it has to
filter on that header and show nothing to an unknown or empty user. Reports under `/docs/<p>/` are the same for every viewer.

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
| `PLATFORM_COOKIE_SECURE` | `false` | `true` with HTTPS (session cookies only over TLS) |
| `PLATFORM_HTTPS_PORT` | `443` | port Traefik serves HTTPS on (8443 here, behind nginx) |
| `PLATFORM_HTTPS_BIND` | `0.0.0.0` | `127.0.0.1` when a reverse proxy on this host forwards to Traefik |
| `PLATFORM_PUBLIC_HTTPS_PORT` | `443` | port plain-HTTP requests are redirected to |
| `PLATFORM_OIDC_PUBLISHER_ROLE` | `platform-publisher` | Keycloak role or group that makes a user a publisher |
| `PLATFORM_OIDC_ISSUER`, `_CLIENT_ID`, `_CLIENT_SECRET` | –, `platform`, – | single sign-on; off while the issuer is unset |
| `PLATFORM_OIDC_ADMIN_ROLE` | `platform-admin` | Keycloak role or group that makes a user an admin |
| `PLATFORM_OIDC_SESSION_HOURS` | `12` | how long a single sign-on session lasts before Keycloak is asked again |
| `PLATFORM_FORWARD_ACCESS_TOKENS` | `false` | keep SSO sessions' access tokens and pass them to apps that set `forward_access_token` |
| `PLATFORM_LOCAL_LOGIN` | `all` | `all`, `admins` or `off`; applies only while single sign-on is configured |
| `PLATFORM_PUBLIC_URL` | – | the URL users open, if it differs from the `Host` header the platform sees |
| `PLATFORM_APPS_URL` | – | a host name per project for apps and reports, like `https://*.apps.example.org`; needs `PLATFORM_PUBLIC_URL` |
| `PLATFORM_PUBLIC_SITE_URL` | – | public site for people from the internet; off while it or the issuer is unset |
| `PLATFORM_PUBLIC_APPS_URL` | – | like `PLATFORM_APPS_URL`, for the public site |
| `PLATFORM_PUBLIC_OIDC_ISSUER`, `_CLIENT_ID`, `_CLIENT_SECRET` | –, `minihost`, – | the public site's own OIDC client |
| `PLATFORM_PUBLIC_OIDC_ADMIN_URL` | derived from the issuer | admin REST API of the public realm, for the sharing search |
| `PLATFORM_PUBLIC_OIDC_SESSION_HOURS` | `2` | session length on the public site |
| `PLATFORM_SMTP_*`, `PLATFORM_NOTIFY_EMAIL` | – | e-mail on failed jobs and deployments |

Apply changes with `docker compose up -d`.

## HTTPS

Traefik serves HTTPS with the certificate in `certs/server.crt` and `certs/server.key`. Plain HTTP on port 80 only redirects to HTTPS.

**Certificates:** `scripts/make-cert.sh <name> [more names/IPs]` creates a small local CA (`certs/minihost-ca.crt`, valid 10 years) and a server certificate signed by it (825 days). Re-run it to renew or add names. The CA stays the same, so nothing has to be imported again.
- **Browsers:** import `certs/minihost-ca.crt` into each browser or OS that uses miniHost. In Firefox, choose Settings → Certificates → Authorities → Import and tick "websites".
- **Linux machines:** copy it to `/usr/local/share/ca-certificates/` and run `update-ca-certificates`. db-02 already trusts it, so the Claude Code helper, curl and git hooks work there.
- **Other Claude Code machines:** copy the file to `~/.config/platform/ca.crt`.
- **Certificate from a real CA** (e.g. FreeIPA): put it in `certs/server.crt` (full chain) and `certs/server.key` instead.

**This host:** an nginx already serves `https://db-02.strigo.lab/` on port 443 (the "nisi-per-quack" site). miniHost therefore runs as follows:
- **Address:** miniHost has its own name, **https://minihost.strigo.lab**, which needs a DNS A record pointing to 192.168.31.28.
- **nginx:** the site file `/etc/nginx/sites-available/minihost` (linked in `sites-enabled`) forwards that name to Traefik on `127.0.0.1:8443`. It passes the websocket headers Shiny needs, and switches off buffering for live logs.
- **Default site:** the quack site is marked `default_server` for port 443, so requests by IP or without a matching name (e.g. project containers calling `https://192.168.31.28/quack`) still reach Quack. Without that marker nginx falls back to the alphabetically first site, which is `minihost`.
- **Certificate copy:** nginx uses a copy of the certificate in `/etc/nginx/ssl/minihost/`. After renewing, copy `certs/server.crt` and `certs/server.key` there again and run `sudo systemctl reload nginx`.
- **.env:** `PLATFORM_HTTPS_PORT=8443`, `PLATFORM_HTTPS_BIND=127.0.0.1`, `PLATFORM_PUBLIC_URL=https://minihost.strigo.lab` and `PLATFORM_COOKIE_SECURE=true`.
- **Keycloak:** the client's redirect URI is `https://minihost.strigo.lab/auth/oidc/callback`, and its post-logout URI is `https://minihost.strigo.lab/login*`.

**Hosts without another web server:** leave `PLATFORM_HTTPS_PORT` at 443, and Traefik serves HTTPS directly.

## Routine tasks

- **Control plane in Go:** `controlplane-go/README.md` says how to switch between it and the
  Python one, and what is different. In its container, the commands are called `minihost ...`
  instead of `python -m app.cli ...`.
- **Update miniHost:** `git pull && docker compose up -d --build`. Running jobs re-attach after the restart.
- **Update R or Python or Quarto:** edit `base-images/*/Dockerfile`, run `base-images/build.sh`, then redeploy the projects.
- **Back up:** `scripts/backup.sh` writes `/var/lib/platform/backups/platform-<time>.tar.gz`, containing a consistent SQLite snapshot plus `data/` and `sites/`. Schedule it with cron on the host and copy the tarballs and `.env` off the machine.
- **Free disk space:** old project images are pruned automatically. The BuildKit cache is not, so run `docker builder prune --filter until=168h` now and then.
- **Look at logs:** `docker compose logs -f controlplane`. Traefik's access log: `docker compose logs -f traefik`.
- **Change `traefik/dynamic.yml`:** edit it in place. The file is bind-mounted on its own, so a
  replaced file (new inode, e.g. after `scp` or `tar`) is invisible to Traefik's file watch; then run
  `docker compose restart traefik`.

## Security notes

- **HTTPS with a local CA.** Traffic is encrypted, but browsers only trust it after the CA is imported. Meant for a VPN or internal network.
- **Publishers run their own code.** A publisher's code runs in containers on this host. Containers are unprivileged and have no Docker socket, but they can reach the network. Give the publisher role only to people you would trust with a server account.
- **The control plane is root on the host**, because it has the Docker socket. Protect the admin accounts accordingly.
- **Project code is trusted code.** Apps and docs are served from the same origin as the control plane, so JavaScript in a deployed app runs with the visiting user's session. Only deploy code you trust. Viewers can't deploy.
- **Apps that receive access tokens can act as their viewers.** With `forward_access_token`, an
  app can use a viewer's token anywhere that accepts it, for as long as it is valid: whatever its
  audience allows, not only the service you had in mind. Keep that audience narrow. Since app code
  is trusted code anyway (see above), the app's `platform.toml` decides. Switch the server
  setting off to stop it for all apps at once.
- Project containers run as an unprivileged user (uid 10001) with memory and CPU limits. They can reach the network, including services on this host. With the control plane in Go they can't reach each other.
- forwardAuth denies any path it doesn't recognise, and rejects path tricks such as `..` and encoded slashes. A project that doesn't exist looks the same to viewers as a project they can't access.
