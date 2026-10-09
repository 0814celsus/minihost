import json
from datetime import timedelta

import pytest
from conftest import csrf_from, login, make_project, make_user

from app.projects import deploy


def token_for(username, admin=True, days=None):
    from app.auth.tokens import create_token
    from app.db import session_scope
    from app.models import User
    with session_scope() as s:
        u = s.query(User).filter_by(username=username).one_or_none()
        if u is None:
            make_user(username, admin=admin)
            u = s.query(User).filter_by(username=username).one()
        plain, _ = create_token(s, u, "test", days)
        return plain


def auth(tok):
    return {"Authorization": f"Bearer {tok}"}


def test_requires_valid_token(client):
    assert client.get("/api/v1/me").status_code == 401
    assert client.get("/api/v1/me", headers=auth("plt_nope")).status_code == 401
    tok = token_for("admin")
    r = client.get("/api/v1/me", headers=auth(tok))
    assert r.status_code == 200 and r.json()["username"] == "admin" and r.json()["is_admin"]


def test_session_cookie_is_not_enough(client):
    make_user("admin", admin=True)
    login(client, "admin")
    assert client.get("/api/v1/projects").status_code == 401


def test_viewer_tokens_cannot_use_admin_api(client):
    tok = token_for("viewer", admin=False)
    assert client.get("/api/v1/me", headers=auth(tok)).status_code == 200
    assert client.get("/api/v1/projects", headers=auth(tok)).json() == []      # manages nothing
    assert client.post("/api/v1/projects", json={"name": "x", "git_url": "/x.git"}, headers=auth(tok)).status_code == 403
    assert client.post("/api/v1/validate", content='runtime = "r"', headers=auth(tok)).status_code == 403


def test_expired_and_revoked_tokens(client):
    from app.db import session_scope, utcnow
    from app.models import ApiToken
    tok = token_for("admin", days=1)
    assert client.get("/api/v1/me", headers=auth(tok)).status_code == 200
    with session_scope() as s:
        s.query(ApiToken).one().expires_at = utcnow() - timedelta(seconds=1)
    assert client.get("/api/v1/me", headers=auth(tok)).status_code == 401
    tok2 = token_for("admin")
    with session_scope() as s:
        s.query(ApiToken).filter(ApiToken.prefix == tok2[:10]).delete()
    assert client.get("/api/v1/me", headers=auth(tok2)).status_code == 401


def test_validate(client):
    h = auth(token_for("admin"))
    ok = client.post("/api/v1/validate", content='runtime = "python"\n[app]\nentrypoint = "app.py"\n', headers=h)
    assert ok.status_code == 200 and ok.json()["manifest"]["app"]["port"] == 3838
    bad = client.post("/api/v1/validate", content='runtime = "julia"\n', headers=h)
    assert bad.status_code == 422 and "runtime" in bad.json()["error"]
    broken = client.post("/api/v1/validate", content="runtime = ", headers=h)
    assert broken.status_code == 422 and "TOML" in broken.json()["error"]


def test_project_lifecycle(client, monkeypatch):
    h = auth(token_for("admin"))
    r = client.post("/api/v1/projects", json={"name": "Bad Name", "git_url": "/x.git"}, headers=h)
    assert r.status_code == 400
    r = client.post("/api/v1/projects", json={"name": "sales", "git_url": "/var/lib/platform/git/sales.git",
                                              "visibility": "all_users"}, headers=h)
    assert r.status_code == 201
    body = r.json()
    assert body["live"] is None and body["urls"]["manage"].endswith("/projects/sales")
    assert client.post("/api/v1/projects", json={"name": "sales", "git_url": "/x"}, headers=h).status_code == 409
    assert [p["name"] for p in client.get("/api/v1/projects", headers=h).json()] == ["sales"]

    r = client.patch("/api/v1/projects/sales", json={"branch": "dev", "description": "Sales"}, headers=h)
    assert r.json()["branch"] == "dev" and r.json()["visibility"] == "all_users"

    from app.db import session_scope
    from app.models import Deployment, Project

    def fake_start(project_id, trigger):
        with session_scope() as s:
            d = Deployment(project_id=project_id, trigger=trigger, status="building")
            s.add(d)
            s.flush()
            return d.id
    monkeypatch.setattr(deploy, "start_deployment", fake_start)
    r = client.post("/api/v1/projects/sales/deploy", headers=h)
    assert r.status_code == 202
    dep = r.json()["deployment"]
    assert dep["status"] == "building" and dep["trigger"] == "api" and not dep["finished"]

    from app import logs
    logs.append(logs.deployment_log(dep["id"]), "line one")
    r = client.get(f"/api/v1/deployments/{dep['id']}/log", headers=h)
    assert r.text == "line one\n" and r.headers["x-finished"] == "false"
    offset = int(r.headers["x-log-offset"])
    logs.append(logs.deployment_log(dep["id"]), "line two")
    r = client.get(f"/api/v1/deployments/{dep['id']}/log?offset={offset}", headers=h)
    assert r.text == "line two\n"
    assert client.get("/api/v1/projects/nope", headers=h).status_code == 404


def test_secrets_access_and_schedule(client):
    import test_schedule_routes as sr
    h = auth(token_for("admin"))
    pid = make_project("sales")
    jid = sr.make_report_job(pid)
    assert client.put("/api/v1/projects/sales/secrets/API_KEY", json={"value": "x"}, headers=h).json()["ok"]
    assert client.put("/api/v1/projects/sales/secrets/bad-key", json={"value": "x"}, headers=h).status_code == 400
    make_user("viewer")
    assert client.put("/api/v1/projects/sales/access/viewer", headers=h).json()["ok"]
    assert client.put("/api/v1/projects/sales/access/ghost", headers=h).json()["result"] == "invited"
    r = client.put(f"/api/v1/reports/{jid}/schedule", headers=h,
                   json={"frequency": "weekly", "start": "2026-10-12", "hour": 7, "weekdays": [0, 2]})
    assert r.status_code == 200 and r.json()["schedule"].startswith("Every Monday and Wednesday at 07:00")
    assert len(r.json()["next_runs"]) == 5
    detail = client.get("/api/v1/projects/sales", headers=h).json()
    assert detail["secrets"] == ["API_KEY"]
    assert [(m["username"], m["role"], m["pending"]) for m in detail["members"]] == [
        ("viewer", "viewer", False), ("ghost", "viewer", True)]
    assert detail["reports"][0]["path"] == "report.qmd" and detail["reports"][0]["schedule"].startswith("Every Monday")
    bad = client.put(f"/api/v1/reports/{jid}/schedule", headers=h, json={"frequency": "monthly", "start": "2026-10-12", "hour": 7})
    assert bad.status_code == 400 and "day of the month" in bad.json()["detail"]


def test_account_page_creates_and_revokes_tokens(client):
    make_user("admin", admin=True)
    csrf = login(client, "admin")
    page = client.post("/account/tokens", data={"csrf": csrf, "name": "claude-code", "days": "90"})
    import re
    tok = re.search(r"(plt_[A-Za-z0-9_-]+)", page.text).group(1)
    assert client.get("/api/v1/me", headers=auth(tok)).status_code == 200
    tid = re.search(r'/account/tokens/(\d+)/delete', page.text).group(1)
    client.post(f"/account/tokens/{tid}/delete", data={"csrf": csrf})
    assert client.get("/api/v1/me", headers=auth(tok)).status_code == 401
    assert tok not in client.get("/account").text   # shown only once


def test_app_endpoints_404_without_app(client):
    h = auth(token_for("admin"))
    make_project("sales")
    assert client.get("/api/v1/projects/sales/app", headers=h).status_code == 404
    assert client.post("/api/v1/projects/sales/app/start", headers=h).status_code == 404


def test_reused_deployment_id_starts_with_a_fresh_log(client, monkeypatch):
    from app import logs
    from app.db import session_scope
    from app.models import Deployment
    monkeypatch.setattr(deploy, "_executor", lambda: type("X", (), {"submit": lambda *a: None})())
    pid = make_project("sales")
    with session_scope() as s:
        next_id = (s.query(Deployment.id).order_by(Deployment.id.desc()).limit(1).scalar() or 0) + 1
    logs.append(logs.deployment_log(next_id), "stale line from a deleted project")
    dep_id = deploy.start_deployment(pid)
    assert dep_id == next_id and not logs.deployment_log(dep_id).exists()
