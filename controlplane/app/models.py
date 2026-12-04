"""ORM models. See docs/admin.md for the overall data model."""

from datetime import datetime

from sqlalchemy import (Boolean, DateTime, ForeignKey, Integer, String, Text,
                        UniqueConstraint)
from sqlalchemy.orm import Mapped, mapped_column, relationship

from app.db import Base, utcnow


class User(Base):
    __tablename__ = "users"

    id: Mapped[int] = mapped_column(primary_key=True)
    username: Mapped[str] = mapped_column(String(64), unique=True)
    # None for users that log in through the OIDC provider
    password_hash: Mapped[str | None] = mapped_column(String(255), nullable=True)
    is_admin: Mapped[bool] = mapped_column(Boolean, default=False)
    # may create projects and deploy the ones they own or co-own
    is_publisher: Mapped[bool] = mapped_column(Boolean, default=False)
    # local | oidc | extern (logged in on the public site, see app/site.py)
    auth_source: Mapped[str] = mapped_column(String(16), default="local")
    # OIDC "sub"; "<issuer>#<sub>" for extern users, so the two realms never mix
    external_id: Mapped[str | None] = mapped_column(String(255), unique=True, nullable=True)
    email: Mapped[str | None] = mapped_column(String(255), nullable=True)
    last_login_at: Mapped[datetime | None] = mapped_column(DateTime, nullable=True)
    # Bumped on password change so existing sessions are invalidated.
    session_version: Mapped[int] = mapped_column(Integer, default=1)
    created_at: Mapped[datetime] = mapped_column(DateTime, default=utcnow)

    @property
    def is_external(self) -> bool:
        return self.auth_source != "local"


class Project(Base):
    __tablename__ = "projects"

    id: Mapped[int] = mapped_column(primary_key=True)
    name: Mapped[str] = mapped_column(String(64), unique=True)
    description: Mapped[str] = mapped_column(Text, default="")
    git_url: Mapped[str] = mapped_column(String(1024))
    branch: Mapped[str] = mapped_column(String(255), default="main")
    git_username: Mapped[str | None] = mapped_column(String(255), nullable=True)
    git_token_enc: Mapped[str | None] = mapped_column(Text, nullable=True)
    ssh_key_enc: Mapped[str | None] = mapped_column(Text, nullable=True)
    # "all_users": every logged-in user; "restricted": admins + explicit grants
    visibility: Mapped[str] = mapped_column(String(16), default="restricted")
    # Reachable on the public site (admins only). Without it, people from the
    # internet can neither be invited nor open the project, even with a share.
    internet: Mapped[bool] = mapped_column(Boolean, default=False)
    webhook_secret: Mapped[str] = mapped_column(String(64))
    poll_interval_minutes: Mapped[int | None] = mapped_column(Integer, nullable=True)
    last_polled_at: Mapped[datetime | None] = mapped_column(DateTime, nullable=True)
    current_deployment_id: Mapped[int | None] = mapped_column(
        ForeignKey("deployments.id", use_alter=True, ondelete="SET NULL"), nullable=True)
    owner_id: Mapped[int | None] = mapped_column(ForeignKey("users.id", ondelete="SET NULL"), nullable=True)
    created_at: Mapped[datetime] = mapped_column(DateTime, default=utcnow)

    owner: Mapped["User | None"] = relationship(foreign_keys=[owner_id])
    invites: Mapped[list["ProjectInvite"]] = relationship(
        back_populates="project", cascade="all, delete-orphan", order_by="ProjectInvite.username")

    current_deployment: Mapped["Deployment | None"] = relationship(
        foreign_keys=[current_deployment_id], post_update=True)
    deployments: Mapped[list["Deployment"]] = relationship(
        back_populates="project", foreign_keys="Deployment.project_id",
        cascade="all, delete-orphan", order_by="Deployment.id.desc()")
    jobs: Mapped[list["Job"]] = relationship(
        back_populates="project", cascade="all, delete-orphan", order_by="Job.name")
    app: Mapped["App | None"] = relationship(back_populates="project", cascade="all, delete-orphan")
    secrets: Mapped[list["Secret"]] = relationship(
        back_populates="project", cascade="all, delete-orphan", order_by="Secret.key")
    grants: Mapped[list["ProjectAccess"]] = relationship(
        back_populates="project", cascade="all, delete-orphan")

    @property
    def manifest(self) -> dict | None:
        d = self.current_deployment
        return d.manifest if d else None


class ProjectAccess(Base):
    """A project shared with a user, as "viewer" or "coowner"."""
    __tablename__ = "project_access"

    user_id: Mapped[int] = mapped_column(ForeignKey("users.id", ondelete="CASCADE"), primary_key=True)
    project_id: Mapped[int] = mapped_column(ForeignKey("projects.id", ondelete="CASCADE"), primary_key=True)
    role: Mapped[str] = mapped_column(String(16), default="viewer")

    user: Mapped[User] = relationship()
    project: Mapped[Project] = relationship(back_populates="grants")


class ProjectInvite(Base):
    """Sharing with someone who hasn't logged in yet; becomes a ProjectAccess at their
    first login (matched on username or e-mail, case-insensitive). Invites for
    people from the internet (audience "extern") are only claimed by extern users
    with a verified e-mail address, internal ones only by everyone else."""
    __tablename__ = "project_invites"
    __table_args__ = (UniqueConstraint("project_id", "username"),)

    id: Mapped[int] = mapped_column(primary_key=True)
    project_id: Mapped[int] = mapped_column(ForeignKey("projects.id", ondelete="CASCADE"), index=True)
    username: Mapped[str] = mapped_column(String(255))  # lower-case username or e-mail
    role: Mapped[str] = mapped_column(String(16), default="viewer")
    audience: Mapped[str] = mapped_column(String(16), default="internal")  # internal | extern
    invited_by_id: Mapped[int | None] = mapped_column(ForeignKey("users.id", ondelete="SET NULL"), nullable=True)
    created_at: Mapped[datetime] = mapped_column(DateTime, default=utcnow)

    project: Mapped[Project] = relationship(back_populates="invites")
    invited_by: Mapped["User | None"] = relationship()


class Deployment(Base):
    __tablename__ = "deployments"

    id: Mapped[int] = mapped_column(primary_key=True)
    project_id: Mapped[int] = mapped_column(ForeignKey("projects.id", ondelete="CASCADE"), index=True)
    # pending | building | rendering | success | failed
    status: Mapped[str] = mapped_column(String(16), default="pending")
    trigger: Mapped[str] = mapped_column(String(16), default="manual")
    commit_sha: Mapped[str | None] = mapped_column(String(64), nullable=True)
    commit_message: Mapped[str | None] = mapped_column(Text, nullable=True)
    image_tag: Mapped[str | None] = mapped_column(String(255), nullable=True)
    manifest_json: Mapped[str | None] = mapped_column(Text, nullable=True)
    error: Mapped[str | None] = mapped_column(Text, nullable=True)
    log_path: Mapped[str] = mapped_column(String(1024), default="")
    created_at: Mapped[datetime] = mapped_column(DateTime, default=utcnow)
    finished_at: Mapped[datetime | None] = mapped_column(DateTime, nullable=True)

    project: Mapped[Project] = relationship(back_populates="deployments", foreign_keys=[project_id])

    @property
    def manifest(self) -> dict | None:
        import json
        return json.loads(self.manifest_json) if self.manifest_json else None

    @property
    def finished(self) -> bool:
        return self.status in ("success", "failed")


class App(Base):
    __tablename__ = "apps"

    project_id: Mapped[int] = mapped_column(ForeignKey("projects.id", ondelete="CASCADE"), primary_key=True)
    # stopped | starting | running | failed
    state: Mapped[str] = mapped_column(String(16), default="stopped")
    container_id: Mapped[str | None] = mapped_column(String(80), nullable=True)
    started_at: Mapped[datetime | None] = mapped_column(DateTime, nullable=True)
    last_activity: Mapped[datetime | None] = mapped_column(DateTime, nullable=True)
    error: Mapped[str | None] = mapped_column(Text, nullable=True)

    project: Mapped[Project] = relationship(back_populates="app")


class Job(Base):
    __tablename__ = "jobs"
    __table_args__ = (UniqueConstraint("project_id", "name"),)

    id: Mapped[int] = mapped_column(primary_key=True)
    project_id: Mapped[int] = mapped_column(ForeignKey("projects.id", ondelete="CASCADE"), index=True)
    name: Mapped[str] = mapped_column(String(64))
    # "command": a [[jobs]] entry from platform.toml (cron in `schedule`)
    # "report": renders one [[docs]] entry
    # Either kind can get a calendar schedule in the UI (`schedule_spec`); for a
    # command job it overrides the cron line from platform.toml.
    kind: Mapped[str] = mapped_column(String(16), default="command")
    doc_path: Mapped[str | None] = mapped_column(String(1024), nullable=True)
    schedule_spec: Mapped[str | None] = mapped_column(Text, nullable=True)
    command_json: Mapped[str] = mapped_column(Text)
    schedule: Mapped[str | None] = mapped_column(String(128), nullable=True)
    timeout_seconds: Mapped[int] = mapped_column(Integer)
    memory: Mapped[str] = mapped_column(String(16))
    render_docs_after: Mapped[bool] = mapped_column(Boolean, default=False)
    enabled: Mapped[bool] = mapped_column(Boolean, default=True)

    project: Mapped[Project] = relationship(back_populates="jobs")
    runs: Mapped[list["Run"]] = relationship(
        back_populates="job", cascade="all, delete-orphan", order_by="Run.id.desc()")

    @property
    def command(self) -> list[str]:
        import json
        return json.loads(self.command_json)

    @property
    def is_report(self) -> bool:
        return self.kind == "report"

    @property
    def label(self) -> str:
        return self.doc_path if self.is_report else self.name

    @property
    def has_schedule(self) -> bool:
        return bool(self.schedule_spec or (not self.is_report and self.schedule))

    @property
    def spec(self):
        from app.schedules import ScheduleSpec
        return ScheduleSpec.from_json(self.schedule_spec) if self.schedule_spec else None

    @property
    def doc(self) -> dict | None:
        """This report's [[docs]] entry in the live manifest (None if it was removed)."""
        m = self.project.manifest or {}
        return next((d for d in m.get("docs", []) if d["path"] == self.doc_path), None)


class Run(Base):
    __tablename__ = "runs"

    id: Mapped[int] = mapped_column(primary_key=True)
    job_id: Mapped[int] = mapped_column(ForeignKey("jobs.id", ondelete="CASCADE"), index=True)
    trigger: Mapped[str] = mapped_column(String(16))  # schedule | manual
    # queued | running | success | failed | timed_out
    status: Mapped[str] = mapped_column(String(16), default="queued")
    exit_code: Mapped[int | None] = mapped_column(Integer, nullable=True)
    container_id: Mapped[str | None] = mapped_column(String(80), nullable=True)
    error: Mapped[str | None] = mapped_column(Text, nullable=True)
    log_path: Mapped[str] = mapped_column(String(1024), default="")
    created_at: Mapped[datetime] = mapped_column(DateTime, default=utcnow)
    started_at: Mapped[datetime | None] = mapped_column(DateTime, nullable=True)
    finished_at: Mapped[datetime | None] = mapped_column(DateTime, nullable=True)

    job: Mapped[Job] = relationship(back_populates="runs")

    @property
    def finished(self) -> bool:
        return self.status in ("success", "failed", "timed_out")


class Secret(Base):
    __tablename__ = "secrets"
    __table_args__ = (UniqueConstraint("project_id", "key"),)

    id: Mapped[int] = mapped_column(primary_key=True)
    project_id: Mapped[int] = mapped_column(ForeignKey("projects.id", ondelete="CASCADE"), index=True)
    key: Mapped[str] = mapped_column(String(128))
    value_enc: Mapped[str] = mapped_column(Text)

    project: Mapped[Project] = relationship(back_populates="secrets")


class OidcToken(Base):
    """The provider's access and refresh token of one single sign-on session, kept
    for apps that receive the viewer's access token (app/auth/app_tokens.py). The
    session cookie holds the random id. Both tokens are encrypted; the row is
    deleted at logout and purged once the session has expired."""
    __tablename__ = "oidc_tokens"

    id: Mapped[str] = mapped_column(String(64), primary_key=True)
    user_id: Mapped[int] = mapped_column(ForeignKey("users.id", ondelete="CASCADE"), index=True)
    site: Mapped[str] = mapped_column(String(16))  # which provider issued it (app/site.py)
    access_token_enc: Mapped[str] = mapped_column(Text)
    # None when the provider sent none, or refused it (its session is over)
    refresh_token_enc: Mapped[str | None] = mapped_column(Text, nullable=True)
    expires_at: Mapped[datetime] = mapped_column(DateTime)  # of the access token
    session_expires_at: Mapped[datetime] = mapped_column(DateTime, index=True)
    created_at: Mapped[datetime] = mapped_column(DateTime, default=utcnow)


class ApiToken(Base):
    """Personal API token. Only a SHA-256 hash is stored; the token is shown once."""
    __tablename__ = "api_tokens"

    id: Mapped[int] = mapped_column(primary_key=True)
    user_id: Mapped[int] = mapped_column(ForeignKey("users.id", ondelete="CASCADE"), index=True)
    name: Mapped[str] = mapped_column(String(64))
    token_hash: Mapped[str] = mapped_column(String(64), unique=True)
    prefix: Mapped[str] = mapped_column(String(16))
    created_at: Mapped[datetime] = mapped_column(DateTime, default=utcnow)
    expires_at: Mapped[datetime | None] = mapped_column(DateTime, nullable=True)
    last_used_at: Mapped[datetime | None] = mapped_column(DateTime, nullable=True)

    user: Mapped[User] = relationship()
