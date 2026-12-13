# Project containers → services on the host: names, TLS, trust

Audience: whoever operates miniHost on db-02 (admins and coding agents).
Background: on 2026-10-13 the `nisi-per-solem` project lost its database
connection twice in one day. Neither failure was in the project's code:
both came from how project containers reach services that run on the host
itself. This page collects what miniHost-side changes have to keep intact.
Project-side details are in `nisi-per-solem/docs/quack-tls.md`.

## The situation on db-02

```
db-02 host
├── nginx :443
│   ├── site "nisi-per-quack"  server_name db-02.strigo.lab  default_server
│   │     → Quack DB server on [::1]:9494 (plain HTTP)
│   │     cert /etc/nginx/ssl/quack/quack.crt (FreeIPA CA STRIGO.LAB, certmonger)
│   ├── site "minihost"        server_name minihost.strigo.lab
│   │     → Traefik 127.0.0.1:8443 (cert certs/server.crt, miniHost local CA)
│   └── site "minihost-apps"   server_name *.apps.strigo.lab (apps and reports, one name per project)
│         → Traefik, same; cert /etc/nginx/ssl/minihost-apps/server.crt (FreeIPA profile minihostApps, certmonger)
└── Docker network "platform-apps": app + job containers of all projects, which can't reach each other
      e.g. QUACK_REMOTE_URI = quack:192.168.31.28:443  (project platform.toml)
```

## Three rules for host services used by project containers

### 1. Containers must use the host's IP, not `db-02.strigo.lab`

db-02's `/etc/hosts` has `127.0.1.1 db-02.strigo.lab db-02`. Docker's
embedded DNS answers from the host resolver, so **inside a project container
`db-02.strigo.lab` resolves to 127.0.1.1, the container's own loopback**.
Verified 2026-10-13:

```sh
sudo docker exec platform-app-nisi-per-solem getent hosts db-02.strigo.lab   # 127.0.1.1
```

Projects therefore address host services by `192.168.31.28`. miniHost sets no
`extra_hosts` on project containers (`HostConfig.ExtraHosts` is null).

Possible platform improvement: a setting like `PLATFORM_EXTRA_HOSTS=db-02.strigo.lab:192.168.31.28`
passed as `extra_hosts` to every project container (`controlplane/app/runtime/containers.py`,
`apps.py`, `jobs.py`). Then projects could use the name, and certificates
would not need an IP SAN. Removing the `127.0.1.1` line from `/etc/hosts` would
work too, but may affect other things on the host.

### 2. Requests by IP must still reach the right nginx site

A request to `https://192.168.31.28/…` carries no matching server name (SNI),
so nginx answers with its **default site for :443**. Without an explicit
`default_server`, nginx uses the first site it loads, and `minihost` sorts
before `nisi-per-quack`. When the miniHost site was added (2026-10-13 12:52),
every container request to Quack suddenly got Traefik's `404` plus a
certificate the container did not trust.

Fix in place: `listen 443 ssl default_server;` (and `[::]:443`) in
`/etc/nginx/sites-available/nisi-per-quack`, also noted in `docs/admin.md`
→ HTTPS. **Any new nginx site on this host must not take over
`default_server`**, or IP-based access from containers breaks again.

```sh
# what does a container-style request (IP, no SNI) get? Expect 400 application/vnd.duckdb
curl -sk -o /dev/null -w "%{http_code} %{content_type}\n" -X POST https://192.168.31.28/quack
```

### 3. The certificate must name the IP, and containers must trust its CA

Since 2026-10-13 the Quack site uses a certificate from the **FreeIPA CA
`STRIGO.LAB`**, renewed by certmonger:

| | |
|---|---|
| Issuer | `O=STRIGO.LAB, CN=Certificate Authority` |
| CA SHA-256 | `14:AD:BE:B0:DB:28:FF:EE:CB:8B:C0:93:92:1C:60:E3:8E:6D:01:CC:63:CF:5A:B1:75:01:3A:E5:53:41:73:86` |
| SAN (required) | `DNS:db-02.strigo.lab`, **`IP:192.168.31.28`** |
| Renewal | certmonger, then `systemctl reload nginx` |

- **IP SAN:** because of rule 1, containers verify the certificate against
  `192.168.31.28`. The first FreeIPA certificate (issued 21:59) had only the DNS
  name, and every container failed with
  `SSL peer certificate or SSH remote key was not OK`. Fixed by:
  ```sh
  sudo getcert resubmit -f /etc/nginx/ssl/quack/quack.crt -D db-02.strigo.lab -A 192.168.31.28
  sudo getcert list -f /etc/nginx/ssl/quack/quack.crt | grep -E 'status|expires'
  ```
  The IP must also be part of the original request (e.g. the setup script in
  the infra repo, `server-image/db-02/setup-ipa-tls.sh`), or a re-created
  request loses it again. FreeIPA only issues an IP SAN when forward and
  reverse DNS for `db-02.strigo.lab` ↔ `192.168.31.28` agree.
- **CA trust:** the base images (`base-images/*/Dockerfile`) only install
  Debian's `ca-certificates`, so the STRIGO.LAB CA is unknown in containers.
  Each project ships it today (`nisi-per-solem/config/ca/strigo-lab-ca.crt`)
  and points curl (`CURL_CA_BUNDLE`) and DuckDB (`ca_cert_file`) at it.
  Possible platform improvement: add the STRIGO.LAB CA to both base images
  (`/usr/local/share/ca-certificates/` + `update-ca-certificates`), so every
  project trusts all `*.strigo.lab` services (Quack, S3 on s3-01, Keycloak)
  without shipping the CA. Never put leaf certificates there.

## Checking from the host

```sh
# certificate served for container-style access, and does it verify by IP against the CA?
openssl s_client -connect 192.168.31.28:443 </dev/null 2>/dev/null | openssl x509 -noout -issuer -enddate -ext subjectAltName
openssl s_client -connect 192.168.31.28:443 -CAfile strigo-lab-ca.crt -verify_ip 192.168.31.28 </dev/null 2>/dev/null | grep 'Verify return code'
#   0 = ok · 64 = IP not in SAN · 19/20/21 = CA not trusted
```

From a project: the nisi-per-solem job `verbindungstest` has a TLS line that
reports curl's exact cause (e.g. `no alternative certificate subject name
matches target ipv4 address '192.168.31.28'`).

## Also observed when miniHost moved to `https://minihost.strigo.lab` (2026-10-13)

Not TLS on the host side, but it hit the same project the same day:

- **Project secrets, report schedules and run history were empty** on the new
  instance (deployment numbers restarted at #1). The project's 9 secrets had to
  be set again, and the weekly report schedule re-created. Apps and jobs started
  without errors but failed at their first use of a secret, e.g. Quack
  connections without `QUACK_TOKEN`. Worth checking `status` for secrets and
  schedules after any move or restore. `PLATFORM_SECRET_KEY` and
  `db/platform.sqlite` belong together; see `docs/admin.md` → "Where state lives".
- **API tokens** from the old instance were no longer valid.
- **`http://` → `https://` redirect drops the `Authorization` header**
  (301 to another scheme), so clients still configured for `http://` got
  `401` instead of a redirect. The CLI in `claude-skills/deploy-to-minihost`
  now defaults to `https://minihost.strigo.lab`.
