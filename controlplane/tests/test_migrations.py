"""Migrations must keep existing data. SQLite rebuilds a table to alter it; with
foreign keys on, dropping the old table used to cascade-delete every dependent row."""

from pathlib import Path

from alembic import command
from alembic.config import Config
from sqlalchemy import text

from app.db import init_engine

ROOT = Path(__file__).resolve().parent.parent


def _config(engine) -> Config:
    cfg = Config(str(ROOT / "alembic.ini"))
    cfg.set_main_option("script_location", str(ROOT / "alembic"))
    cfg.attributes["engine"] = engine
    return cfg


def test_upgrades_keep_dependent_rows(settings_env):
    settings_env.ensure_dirs()
    engine = init_engine(f"sqlite:///{settings_env.db_path}")
    cfg = _config(engine)
    command.upgrade(cfg, "0001")
    with engine.begin() as c:
        c.execute(text("INSERT INTO users (id, username, password_hash, is_admin, session_version, created_at) "
                       "VALUES (1, 'ann', 'x', 1, 1, '2026-01-01')"))
        c.execute(text("INSERT INTO projects (id, name, description, git_url, branch, visibility, webhook_secret, "
                       "created_at) VALUES (1, 'p', '', '/x.git', 'main', 'restricted', 's', '2026-01-01')"))
        c.execute(text("INSERT INTO deployments (id, project_id, status, trigger, log_path, created_at) "
                       "VALUES (1, 1, 'success', 'manual', '', '2026-01-01')"))
        c.execute(text("UPDATE projects SET current_deployment_id = 1"))
        c.execute(text("INSERT INTO jobs (id, project_id, name, command_json, timeout_seconds, memory, "
                       "render_docs_after, enabled) VALUES (1, 1, 'etl', '[]', 60, '1g', 0, 1)"))
        c.execute(text("INSERT INTO runs (id, job_id, trigger, status, log_path, created_at) "
                       "VALUES (1, 1, 'manual', 'success', '', '2026-01-01')"))
        c.execute(text("INSERT INTO secrets (id, project_id, key, value_enc) VALUES (1, 1, 'K', 'v')"))
        c.execute(text("INSERT INTO apps (project_id, state) VALUES (1, 'stopped')"))
        c.execute(text("INSERT INTO project_access (user_id, project_id) VALUES (1, 1)"))
    command.upgrade(cfg, "head")
    with engine.connect() as c:
        counts = {t: c.execute(text(f"SELECT count(*) FROM {t}")).scalar()
                  for t in ("users", "projects", "deployments", "jobs", "runs", "secrets", "apps", "project_access")}
        assert counts == dict.fromkeys(counts, 1), counts
        assert c.execute(text("SELECT current_deployment_id FROM projects")).scalar() == 1
        assert c.execute(text("SELECT role FROM project_access")).scalar() == "viewer"
        assert c.execute(text("PRAGMA foreign_keys")).scalar() == 1   # back on for normal use
