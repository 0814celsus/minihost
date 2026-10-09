"""Runtime configuration, read from PLATFORM_* environment variables."""

from functools import lru_cache
from pathlib import Path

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
    # Local username/password accounts: "all", "admins" (break-glass only) or "off"
    local_login: str = "all"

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
