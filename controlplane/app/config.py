"""Runtime configuration, read from PLATFORM_* environment variables."""

from functools import lru_cache
from pathlib import Path
from urllib.parse import urlsplit

from pydantic_settings import BaseSettings, SettingsConfigDict


class Settings(BaseSettings):
    model_config = SettingsConfigDict(env_prefix="PLATFORM_")

    # All state lives below this directory. The control plane runs in a container
    # but creates sibling containers with bind mounts, so this path must be
    # identical on the host and inside the control-plane container.
    root: Path = Path("/var/lib/platform")

    secret_key: str = "change-me"
    cookie_secure: bool = False
    session_max_age_days: int = 14
    # Base URL users reach the platform at, e.g. http://platform.internal. Only
    # needed when it can't be derived from the request (OIDC redirect URIs).
    public_url: str | None = None

    # Single sign-on with an OIDC provider such as Keycloak (off when issuer unset).
    oidc_issuer: str | None = None          # e.g. https://kc.example.com/realms/main
    oidc_client_id: str = "platform"
    oidc_client_secret: str | None = None
    oidc_scopes: str = "openid profile email"
    oidc_admin_role: str = "platform-admin"  # realm/client role or group that makes an admin
    oidc_publisher_role: str = "platform-publisher"  # may create + deploy own projects
    oidc_button_label: str = "Log in with Keycloak"
    oidc_session_hours: int = 12            # then re-checked with the provider
    # Keep each single sign-on login's access and refresh token (encrypted) and pass
    # the viewer's access token to apps whose platform.toml sets
    # `[app] forward_access_token = true`. See app/auth/app_tokens.py.
    forward_access_tokens: bool = False
    # Local username/password accounts: "all", "admins" (break-glass only) or "off"
    local_login: str = "all"

    # Public site for people outside the LAN (off unless both URL and issuer are set).
    # It answers on its own host name, logs people in through a second OIDC issuer
    # (a separate Keycloak realm), serves only the viewer routes and only projects
    # that an admin has switched on for the internet. See app/site.py.
    public_site_url: str | None = None          # e.g. https://portal.example.org
    public_oidc_issuer: str | None = None       # e.g. https://sso.example.org/realms/extern
    public_oidc_client_id: str = "minihost"
    public_oidc_client_secret: str | None = None
    # The realm's admin REST API, for finding people to share with. A public
    # Keycloak host name usually doesn't serve /admin, so this can point at
    # Keycloak directly, e.g. https://kc.internal:8443/admin/realms/extern
    public_oidc_admin_url: str | None = None
    public_oidc_session_hours: int = 2

    docker_network: str = "platform"
    image_prefix: str = "platform"
    r_base_image: str = "platform/r-base:latest"
    py_base_image: str = "platform/py-base:latest"
    # uid of the unprivileged user baked into the base images
    container_uid: int = 10001

    timezone: str = "UTC"
    max_concurrent_builds: int = 2
    max_concurrent_jobs: int = 4
    max_running_apps: int = 10
    default_idle_timeout: str = "30m"
    default_app_memory: str = "2g"
    default_job_memory: str = "4g"
    default_job_timeout: str = "1h"
    app_cpus: float = 2.0
    job_cpus: float = 4.0
    reaper_interval_seconds: int = 60
    keep_runs_per_job: int = 50
    keep_deployments: int = 5
    keep_report_versions: int = 20

    smtp_host: str | None = None
    smtp_port: int = 587
    smtp_user: str | None = None
    smtp_password: str | None = None
    smtp_from: str = "platform@localhost"
    notify_email: str | None = None

    @property
    def oidc_enabled(self) -> bool:
        return bool(self.oidc_issuer)

    @property
    def public_site_enabled(self) -> bool:
        return bool(self.public_site_url and self.public_oidc_issuer)

    @property
    def public_site_host(self) -> str | None:
        """Lower-case host name of the public site, or None when it is off."""
        if not self.public_site_enabled:
            return None
        return (urlsplit(self.public_site_url).hostname or "").lower() or None

    @property
    def db_path(self) -> Path:
        return self.root / "db" / "platform.sqlite"

    @property
    def logs_dir(self) -> Path:
        return self.root / "logs"

    @property
    def builds_dir(self) -> Path:
        return self.root / "builds"

    @property
    def data_dir(self) -> Path:
        return self.root / "data"

    @property
    def sites_dir(self) -> Path:
        return self.root / "sites"

    @property
    def git_dir(self) -> Path:
        return self.root / "git"

    @property
    def backups_dir(self) -> Path:
        return self.root / "backups"

    def ensure_dirs(self) -> None:
        for d in (self.db_path.parent, self.logs_dir, self.builds_dir, self.data_dir,
                  self.sites_dir, self.git_dir, self.backups_dir):
            d.mkdir(parents=True, exist_ok=True)


@lru_cache
def get_settings() -> Settings:
    return Settings()
