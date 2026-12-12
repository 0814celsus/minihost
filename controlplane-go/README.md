# miniHost control plane in Go

A port of `../controlplane` (Python). It uses the same database, encryption key, session cookies, password hashes, files and container labels, so you can switch between the two at any time.

## Switching

Run these in the repository root:

```sh
scripts/backup.sh                                # first, to be safe
docker compose -f docker-compose.yml -f docker-compose.go.yml up -d --build
docker compose -f docker-compose.yml up -d       # back to Python
```

Leave out a service name: Traefik and the static server get another configuration too (see "Security"). Running apps and jobs carry on during the switch, but open pages lose their connection for a few seconds. Deployments that are being built are marked as failed, as with any restart. Never run both versions at once: they would manage the same containers.

With `COMPOSE_FILE=docker-compose.yml:docker-compose.go.yml` in `.env`, every `docker compose` command here uses Go. Without it, a plain `docker compose up -d` goes back to Python.

## Command line

| Python | Go |
|---|---|
| `docker compose exec controlplane python -m app.cli create-user bob --admin` | `docker compose exec controlplane minihost create-user bob --admin` |

`set-password`, `create-token` and `backup` change the same way. `minihost help` lists everything. `scripts/backup.sh` works with both.

## Differences from Python

- The preview of a schedule no longer lists a run twice on the day summer time ends.
- A Git URL that starts with `-` can't be used to pass options to `git`.
- Log pages continue where they were after a lost connection, instead of starting over.
- `X-Platform-User` and `X-Platform-Email` are sent as UTF-8, not Latin-1.
- API errors for invalid input have a text in `detail`, not a list. Some messages are worded differently.
- There is no log line per request; Traefik's access log has them.

Unchanged on purpose: numeric weekdays in `platform.toml` schedules count from **0 = Monday**, unlike in Unix cron, and day of month and weekday must both match. Names such as `mon-fri` avoid the confusion.

## Security

Apps and reports run project code, and some are open to the internet. These rules limit what that code, or someone who breaks into it, can reach. The Python version has none of them.

- **No sessions for apps.** Traefik passes an app the browser's cookies without `platform_*`. Before, every app got its viewers' sessions, also those of admins. This needs `traefik/dynamic.go.yml`.
- **A network for the platform itself.** The control plane and the static server (which has all reports, without a login) are on `platform-core`. Apps and jobs are on `platform`. Only Traefik is on both.
- **Reports can't link out.** Symbolic links that leave a report's release are removed after rendering, and the log says so. Before, a report could overwrite any file through the control plane, or publish another project's reports.
- **Repositories can't link out.** `platform.toml`, `Dockerfile` and the files they name must be in the repository.
- **No Traefik labels on images.** A container doesn't start if its image has a `traefik.*` label, which could set up a route past the login.
- **Containers** can't gain privileges (`no-new-privileges`), lack `NET_RAW` and `MKNOD`, and may have 4096 processes and threads. An app's output in Docker is limited to 3 files of 50 MB.
- **People from the internet** need a confirmed e-mail address, which is also their username. An account that logged in before with an unconfirmed address can still do so, with a warning in the log.
- **Unknown host names count as the public site** if both `PLATFORM_PUBLIC_URL` and the public site are configured. So the internal pages only answer on the host name in `PLATFORM_PUBLIC_URL`, not on an IP address or a short name.
- Pages of the control plane can't be shown in a frame on another page.

## Code

| Package | What it does |
|---|---|
| `cmd/minihost` | command line, startup and shutdown |
| `internal/web` | pages, JSON API, forwardAuth for Traefik, log streams |
| `internal/auth`, `sharing`, `site` | rights, single sign-on, API tokens, invites, the public site |
| `internal/deploy` | clone, build, activate, roll back |
| `internal/apps`, `jobs`, `reports` | running apps, jobs and renders |
| `internal/docker` | Docker API; `dockertest` is the fake used in tests |
| `internal/store` | SQLite database and migrations |
| `internal/manifest`, `schedule`, `cron`, `units` | `platform.toml` and schedules |

## Tests

```sh
go test -race ./...
MINIHOST_TEST_IMAGE=platform/py-base:latest go test -run TestDaemon ./internal/docker
```

The second line uses the real Docker daemon. Its containers have their own kind and network, so a running miniHost ignores them.

Don't run `minihost serve` against a Docker daemon that another miniHost uses.
