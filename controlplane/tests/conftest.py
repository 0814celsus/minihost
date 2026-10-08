import re

import pytest
from fastapi.testclient import TestClient


@pytest.fixture(autouse=True)
def settings_env(tmp_path, monkeypatch):
    monkeypatch.setenv("PLATFORM_ROOT", str(tmp_path / "platform"))
    monkeypatch.setenv("PLATFORM_SECRET_KEY", "test-secret")
    from app.config import get_settings
    get_settings.cache_clear()
    yield get_settings()
    get_settings.cache_clear()


@pytest.fixture
def client(settings_env):
    from app.main import create_app
    with TestClient(create_app(background=False)) as c:
        yield c


@pytest.fixture
def db(client):
    from app.db import session_scope
    with session_scope() as s:
        yield s


def make_user(username, password="password123", admin=False):
    from app.auth.passwords import hash_password
    from app.db import session_scope
    from app.models import User
    with session_scope() as s:
        u = User(username=username, password_hash=hash_password(password), is_admin=admin)
        s.add(u)
        s.flush()
        return u.id


def make_project(name, visibility="restricted", grant_to=None):
    from app.db import session_scope
    from app.models import Project, ProjectAccess
    with session_scope() as s:
        p = Project(name=name, git_url="/nowhere.git", webhook_secret="hooksecret", visibility=visibility)
        s.add(p)
        s.flush()
        for uid in grant_to or []:
            s.add(ProjectAccess(user_id=uid, project_id=p.id))
        return p.id


def csrf_from(html: str) -> str:
    return re.search(r'name="csrf" value="([^"]+)"', html).group(1)


def login(client, username, password="password123"):
    page = client.get("/login")
    r = client.post("/login", data={"username": username, "password": password, "next": "/",
                                    "csrf": csrf_from(page.text)}, follow_redirects=False)
    assert r.status_code == 303, r.text
    return csrf_from(client.get("/account").text)
