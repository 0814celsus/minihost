from conftest import csrf_from, login, make_user

from app.auth.passwords import hash_password, verify_password
from app.web.routes_auth import safe_next


def test_password_hashing():
    h = hash_password("correct horse")
    assert verify_password(h, "correct horse")
    assert not verify_password(h, "wrong horse")
    assert not verify_password("not-a-hash", "x")


def test_unauthenticated_portal_redirects_to_login(client):
    r = client.get("/", headers={"Accept": "text/html"}, follow_redirects=False)
    assert r.status_code == 303 and r.headers["location"] == "/login?next=%2F"


def test_wrong_password_is_rejected(client):
    make_user("ann")
    page = client.get("/login")
    r = client.post("/login", data={"username": "ann", "password": "nope-nope", "csrf": csrf_from(page.text)})
    assert r.status_code == 400 and "Wrong username or password" in r.text


def test_login_requires_csrf(client):
    make_user("ann")
    client.get("/login")
    r = client.post("/login", data={"username": "ann", "password": "password123"})
    assert r.status_code == 403


def test_login_and_logout(client):
    make_user("ann")
    csrf = login(client, "ann")
    assert client.get("/").status_code == 200
    client.post("/logout", data={"csrf": csrf})
    assert client.get("/", headers={"Accept": "text/html"}, follow_redirects=False).status_code == 303


def test_password_change_invalidates_other_sessions(client):
    from fastapi.testclient import TestClient
    make_user("ann")
    other = TestClient(client.app)
    login(other, "ann")
    csrf = login(client, "ann")
    r = client.post("/account/password", data={"csrf": csrf, "current": "password123",
                                               "new": "new-password-1", "confirm": "new-password-1"})
    assert r.status_code == 200 and "Password changed" in r.text
    assert client.get("/").status_code == 200          # this session was refreshed
    assert other.get("/", headers={"Accept": "text/html"}, follow_redirects=False).status_code == 303


def test_viewer_cannot_use_admin_pages(client):
    make_user("viewer")
    login(client, "viewer")
    assert client.get("/users").status_code == 403
    assert client.get("/projects/new").status_code == 403


def test_safe_next_blocks_open_redirects():
    assert safe_next("/apps/x/?a=1") == "/apps/x/?a=1"
    for bad in ("https://evil.com", "//evil.com", "/\\evil.com", "", None):
        assert safe_next(bad) == "/"
