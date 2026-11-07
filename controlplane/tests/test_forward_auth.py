import pytest
from conftest import login, make_project, make_user


def verify(client, uri, html=True):
    headers = {"X-Forwarded-Uri": uri}
    if html:
        headers["Accept"] = "text/html,application/xhtml+xml"
    return client.get("/auth/verify", headers=headers, follow_redirects=False)


def test_anonymous_browser_is_sent_to_login(client):
    make_project("sales")
    r = verify(client, "/apps/sales/?tab=2")
    assert r.status_code == 302
    assert r.headers["location"] == "/login?next=%2Fapps%2Fsales%2F%3Ftab%3D2"


def test_login_redirect_is_absolute_on_public_host(client):
    make_project("sales")
    r = client.get("/auth/verify", headers={"X-Forwarded-Uri": "/docs/sales/", "Accept": "text/html",
                                            "X-Forwarded-Host": "platform.internal",
                                            "X-Forwarded-Proto": "http"}, follow_redirects=False)
    assert r.headers["location"] == "http://platform.internal/login?next=%2Fdocs%2Fsales%2F"


def test_anonymous_xhr_gets_401(client):
    make_project("sales")
    assert verify(client, "/docs/sales/index.html", html=False).status_code == 401


@pytest.mark.parametrize("uri", ["/", "/static/x", "/appsales/", "/docs", "/apps/",
                                 "/docs/sales/../other/x", "/docs/sales/%2e%2e/other/",
                                 "/docs/sales%2f..%2fother/", "/apps/sales/./x", "/docs/sales\\..\\x"])
def test_unknown_and_traversal_paths_are_denied(client, uri):
    make_user("admin", admin=True)
    make_project("sales")
    login(client, "admin")
    assert verify(client, uri).status_code == 403


def test_viewer_without_grant_is_forbidden(client):
    make_user("viewer")
    make_project("sales")
    login(client, "viewer")
    assert verify(client, "/apps/sales/").status_code == 403
    assert verify(client, "/docs/sales/").status_code == 403


def test_viewer_with_grant_passes_with_user_header(client):
    uid = make_user("viewer")
    make_project("sales", grant_to=[uid])
    login(client, "viewer")
    r = verify(client, "/apps/sales/session/abc")
    assert r.status_code == 200 and r.headers["x-platform-user"] == "viewer"


def test_email_header_is_always_sent(client):
    from app.db import session_scope
    from app.models import User
    uid = make_user("viewer")
    make_project("sales", grant_to=[uid])
    login(client, "viewer")
    # sent even when empty, so Traefik replaces a header the client may have set
    assert verify(client, "/apps/sales/").headers["x-platform-email"] == ""
    with session_scope() as s:
        s.get(User, uid).email = "viewer@example.org"
    assert verify(client, "/apps/sales/").headers["x-platform-email"] == "viewer@example.org"


def test_all_users_visibility(client):
    make_user("viewer")
    make_project("public-ish", visibility="all_users")
    login(client, "viewer")
    assert verify(client, "/docs/public-ish/report.html").status_code == 200


def test_admin_sees_everything_and_missing_project_is_404(client):
    make_user("admin", admin=True)
    make_project("sales")
    login(client, "admin")
    assert verify(client, "/docs/sales/").status_code == 200
    assert verify(client, "/docs/nope/").status_code == 404


def test_missing_project_does_not_leak_to_viewers(client):
    make_user("viewer")
    login(client, "viewer")
    assert verify(client, "/docs/nope/").status_code == 403


def test_app_requests_record_activity(client):
    from app.runtime import apps
    make_user("admin", admin=True)
    make_project("sales")
    login(client, "admin")
    apps._last_request.pop("sales", None)
    verify(client, "/apps/sales/")
    assert "sales" in apps._last_request


def test_query_strings_with_dots_are_fine(client):
    make_user("admin", admin=True)
    make_project("sales")
    login(client, "admin")
    assert verify(client, "/docs/sales/report.html?v=1.2&p=../x").status_code == 200
