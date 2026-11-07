import json

import pytest
from conftest import login, make_user

from app.projects import deploy


def setup_project():
    """sales: owned by publisher pat; cora co-owner, cpub co-owner+publisher, vic viewer."""
    from app.db import session_scope
    from app.models import Deployment, Project, ProjectAccess, User
    ids = {name: make_user(name, admin=(name == "admin")) for name in ("admin", "pat", "cora", "cpub", "vic", "out")}
    with session_scope() as s:
        for name in ("pat", "cpub"):
            s.get(User, ids[name]).is_publisher = True
        p = Project(name="sales", git_url="/x.git", webhook_secret="h", owner_id=ids["pat"])
        s.add(p)
        s.flush()
        d = Deployment(project=p, status="success", commit_sha="abc", image_tag="img",
                       manifest_json=json.dumps({"runtime": "r", "app": None, "docs": [], "jobs": [], "env": {}}))
        s.add(d)
        s.flush()
        p.current_deployment_id = d.id
        s.add_all([ProjectAccess(user_id=ids["cora"], project_id=p.id, role="coowner"),
                   ProjectAccess(user_id=ids["cpub"], project_id=p.id, role="coowner"),
                   ProjectAccess(user_id=ids["vic"], project_id=p.id, role="viewer")])
        return p.id, d.id, ids


@pytest.fixture
def no_side_effects(monkeypatch):
    calls = []
    monkeypatch.setattr(deploy, "start_deployment", lambda pid, trigger="manual": calls.append(("deploy", pid)) or 1)
    monkeypatch.setattr(deploy, "delete_project", lambda pid: calls.append(("delete", pid)))
    monkeypatch.setattr(deploy, "rollback", lambda dep_id: calls.append(("rollback", dep_id)))
    return calls


def as_user(client, name):
    from fastapi.testclient import TestClient
    c = TestClient(client.app)
    return c, login(c, name)


@pytest.mark.parametrize("who,page,deploy_,delete_", [
    ("admin", 200, True, True),
    ("pat", 200, True, True),      # owner + publisher
    ("cpub", 200, True, False),    # co-owner + publisher: deploys, can't delete
    ("cora", 200, False, False),   # co-owner without publisher role
    ("vic", 403, False, False),    # viewer
    ("out", 404, False, False),    # no access: project looks nonexistent
])
def test_permission_matrix(client, no_side_effects, who, page, deploy_, delete_):
    setup_project()
    c, csrf = as_user(client, who)
    assert c.get("/projects/sales").status_code == page
    r = c.post("/projects/sales/deploy", data={"csrf": csrf}, follow_redirects=False)
    assert (r.status_code == 303) is deploy_, r.status_code
    r = c.post("/projects/sales/delete", data={"csrf": csrf, "confirm": "sales"}, follow_redirects=False)
    assert (r.status_code == 303) is delete_, r.status_code
    r = c.post("/projects/sales/settings", data={"csrf": csrf, "git_url": "/y.git"}, follow_redirects=False)
    assert (r.status_code == 303) is deploy_


def test_project_page_shows_only_allowed_controls(client):
    setup_project()
    cora, _ = as_user(client, "cora")
    html = cora.get("/projects/sales").text
    assert 'id="sharing"' in html and "Deploy latest" not in html and 'id="settings"' not in html
    assert "Delete project" not in html and "you are a co-owner" in html
    pat, _ = as_user(client, "pat")
    html = pat.get("/projects/sales").text
    assert "Deploy latest" in html and "Delete project" in html and "you are the owner" in html
    assert "Change owner" not in html


def test_coowner_shares_and_changes_roles(client):
    from app.db import session_scope
    from app.models import ProjectAccess
    pid, _, ids = setup_project()
    cora, csrf = as_user(client, "cora")
    r = cora.post("/projects/sales/share", data={"csrf": csrf, "who": "out", "role": "viewer"}, follow_redirects=False)
    assert r.status_code == 303 and "shared=out%3Agranted" in r.headers["location"]
    cora.post("/projects/sales/share", data={"csrf": csrf, "who": "OUT", "role": "coowner"})   # case-insensitive
    with session_scope() as s:
        assert s.get(ProjectAccess, (ids["out"], pid)).role == "coowner"
    cora.post("/projects/sales/share/remove", data={"csrf": csrf, "who": "out"})
    with session_scope() as s:
        assert s.get(ProjectAccess, (ids["out"], pid)) is None
    r = cora.post("/projects/sales/share", data={"csrf": csrf, "who": "pat", "role": "viewer"}, follow_redirects=False)
    assert "owns+this+project" in r.headers["location"] or "owns%20this%20project" in r.headers["location"]


def test_viewer_cannot_share_or_see_management(client):
    setup_project()
    vic, csrf = as_user(client, "vic")
    assert vic.post("/projects/sales/share", data={"csrf": csrf, "who": "out", "role": "viewer"}).status_code == 403
    assert vic.post("/projects/sales/visibility", data={"csrf": csrf, "visibility": "all_users"}).status_code == 403
    html = vic.get("/").text
    assert "sales" in html and "/projects/sales" not in html


def test_visibility_and_owner_change(client):
    from app.db import session_scope
    from app.models import Project, ProjectAccess
    pid, _, ids = setup_project()
    pat, csrf = as_user(client, "pat")
    pat.post("/projects/sales/visibility", data={"csrf": csrf, "visibility": "all_users"})
    out, _ = as_user(client, "out")
    assert out.get("/reports/sales").status_code == 200       # everyone may view now
    assert pat.post("/projects/sales/owner", data={"csrf": csrf, "user_id": str(ids["cora"])}).status_code == 403
    admin, acsrf = as_user(client, "admin")
    admin.post("/projects/sales/owner", data={"csrf": acsrf, "user_id": str(ids["cora"])})
    with session_scope() as s:
        assert s.get(Project, pid).owner_id == ids["cora"]
        assert s.get(ProjectAccess, (ids["cora"], pid)) is None           # owner, not grantee
        assert s.get(ProjectAccess, (ids["pat"], pid)).role == "coowner"  # old owner keeps access


def test_invites_are_claimed_at_first_sso_login(client):
    from app.auth import oidc
    from app.db import session_scope
    from app.models import ProjectAccess, ProjectInvite
    pid, _, _ = setup_project()
    pat, csrf = as_user(client, "pat")
    r = pat.post("/projects/sales/share", data={"csrf": csrf, "who": "newbie", "role": "coowner"}, follow_redirects=False)
    assert "newbie%3Ainvited" in r.headers["location"]
    pat.post("/projects/sales/share", data={"csrf": csrf, "who": "Mail@Example.com", "role": "viewer"})
    assert "invited, gets access at first login" in pat.get("/projects/sales").text
    with session_scope() as s:
        u = oidc.provision(s, {"sub": "s1", "preferred_username": "newbie"}, {"platform-publisher"})
        assert u.is_publisher and s.get(ProjectAccess, (u.id, pid)).role == "coowner"
        m = oidc.provision(s, {"sub": "s2", "preferred_username": "mona", "email": "mail@example.com"}, set())
        assert s.get(ProjectAccess, (m.id, pid)).role == "viewer"
        assert s.query(ProjectInvite).count() == 0


def test_local_user_creation_claims_invites(client):
    from app.db import session_scope
    from app.models import ProjectAccess, User
    pid, _, _ = setup_project()
    pat, csrf = as_user(client, "pat")
    pat.post("/projects/sales/share", data={"csrf": csrf, "who": "lena", "role": "viewer"})
    admin, acsrf = as_user(client, "admin")
    admin.post("/users", data={"csrf": acsrf, "username": "lena", "password": "password123"})
    with session_scope() as s:
        lena = s.query(User).filter_by(username="lena").one()
        assert s.get(ProjectAccess, (lena.id, pid)) is not None


def test_publisher_creates_and_owns_projects(client):
    from app.db import session_scope
    from app.models import Project
    setup_project()
    pat, csrf = as_user(client, "pat")
    r = pat.post("/projects", data={"csrf": csrf, "name": "pats-app", "git_url": "/z.git"}, follow_redirects=False)
    assert r.status_code == 303
    with session_scope() as s:
        assert s.query(Project).filter_by(name="pats-app").one().owner.username == "pat"
    vic, vcsrf = as_user(client, "vic")
    assert vic.get("/projects/new").status_code == 403
    assert "New project" in pat.get("/").text and "New project" not in vic.get("/").text


def test_share_search_merges_realm_and_local(client, monkeypatch):
    from app.auth import directory
    setup_project()
    monkeypatch.setattr(directory, "realm_search", lambda q, limit=10: [
        {"username": "kc-anna", "email": "anna@x.org", "name": "Anna K", "source": "realm"},
        {"username": "vic", "email": None, "name": "", "source": "realm"}])     # already a member
    pat, _ = as_user(client, "pat")
    html = pat.get("/projects/sales/share/search?q=an").text
    assert 'value="kc-anna"' in html and "Anna K" in html and 'value="vic"' not in html
    # what htmx actually sends: the input's own name and value
    assert 'value="kc-anna"' in pat.get("/projects/sales/share/search?who=an").text
    # no JavaScript expression on the input (htmx 2.0.4 has no `event` there)
    assert "hx-vals" not in pat.get("/projects/sales").text


def test_admin_base_url():
    from app.auth.directory import _admin_base
    assert _admin_base("https://sso:8443/realms/strigo") == "https://sso:8443/admin/realms/strigo"


def test_api_follows_the_same_rules(client, no_side_effects):
    from test_api import auth, token_for
    setup_project()
    pat = auth(token_for("pat"))
    cora = auth(token_for("cora"))
    out = auth(token_for("out"))
    assert [p["name"] for p in client.get("/api/v1/projects", headers=pat).json()] == ["sales"]
    assert client.post("/api/v1/projects/sales/deploy", headers=pat).status_code == 202
    assert client.post("/api/v1/projects/sales/deploy", headers=cora).status_code == 403
    assert client.get("/api/v1/projects/sales", headers=out).status_code == 404
    r = client.post("/api/v1/projects", json={"name": "pat-new", "git_url": "/x.git"}, headers=pat)
    assert r.status_code == 201 and r.json()["owner"] == "pat"
    assert client.post("/api/v1/projects", json={"name": "cora-new", "git_url": "/x.git"}, headers=cora).status_code == 403
    r = client.put("/api/v1/projects/sales/access/someone", json={"role": "coowner"}, headers=cora)
    assert r.json()["result"] == "invited"
    detail = client.get("/api/v1/projects/sales", headers=cora).json()
    assert detail["role"] == "coowner" and detail["can_deploy"] is False and detail["owner"] == "pat"
