from conftest import login, make_project, make_user


def test_viewer_sees_only_permitted_projects(client):
    uid = make_user("viewer")
    make_project("granted", grant_to=[uid])
    make_project("everyone", visibility="all_users")
    make_project("secretproj")
    login(client, "viewer")
    html = client.get("/").text
    assert "granted" in html and "everyone" in html and "secretproj" not in html
    assert "New project" not in html


def test_admin_sees_all_and_can_open_project_page(client):
    make_user("admin", admin=True)
    make_project("secretproj")
    login(client, "admin")
    assert "secretproj" in client.get("/").text
    page = client.get("/projects/secretproj")
    assert page.status_code == 200 and "not deployed yet" in page.text


def test_create_project_validates_name(client):
    make_user("admin", admin=True)
    csrf = login(client, "admin")
    r = client.post("/projects", data={"csrf": csrf, "name": "Bad Name", "git_url": "/x.git"})
    assert r.status_code == 400 and "lowercase" in r.text
    r = client.post("/projects", data={"csrf": csrf, "name": "good", "git_url": "/x.git"},
                    follow_redirects=False)
    assert r.status_code == 303 and r.headers["location"] == "/projects/good"


def test_secrets_are_encrypted(client):
    from app.crypto import decrypt
    from app.db import session_scope
    from app.models import Secret
    make_user("admin", admin=True)
    make_project("sales")
    csrf = login(client, "admin")
    client.post("/projects/sales/secrets", data={"csrf": csrf, "key": "API_KEY", "value": "s3cret"})
    with session_scope() as s:
        sec = s.query(Secret).one()
        assert sec.value_enc != "s3cret" and decrypt(sec.value_enc) == "s3cret"
    assert "s3cret" not in client.get("/projects/sales").text


def test_cannot_remove_last_admin(client):
    make_user("admin", admin=True)
    csrf = login(client, "admin")
    from app.db import session_scope
    from app.models import User
    with session_scope() as s:
        uid = s.query(User).one().id
    r = client.post(f"/users/{uid}/admin", data={"csrf": csrf})
    assert r.status_code == 400 and "last admin" in r.text



def test_db_sessions_commit_before_the_response():
    """get_db must use scope="function": with the default request scope FastAPI
    commits after sending the response, so a redirect could race ahead of the write."""
    from fastapi.routing import APIRoute

    from app.db import get_db
    from app.web import routes_auth, routes_content, routes_projects, routes_users

    def walk(dep):
        for d in dep.dependencies:
            if d.call is get_db:
                yield d
            yield from walk(d)

    checked = 0
    routes = [r for m in (routes_auth, routes_content, routes_projects, routes_users) for r in m.router.routes]
    for route in routes:
        if isinstance(route, APIRoute):
            for d in walk(route.dependant):
                assert d.scope == "function", f"{route.path} uses get_db with scope {d.scope!r}"
                checked += 1
    assert checked > 20
