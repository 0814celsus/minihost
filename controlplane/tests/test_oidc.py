import base64
import json
import re

import pytest
from conftest import csrf_from, login, make_user
from fastapi.responses import RedirectResponse

from app.auth import oidc


def jwt(claims: dict) -> str:
    body = base64.urlsafe_b64encode(json.dumps(claims).encode()).decode().rstrip("=")
    return f"e30.{body}.sig"


@pytest.fixture
def oidc_on(monkeypatch, settings_env):
    monkeypatch.setenv("PLATFORM_OIDC_ISSUER", "http://kc.test/realms/main")
    monkeypatch.setenv("PLATFORM_OIDC_CLIENT_SECRET", "s3cret")
    from app.config import get_settings
    get_settings.cache_clear()
    oidc.reset_client()
    yield get_settings()
    oidc.reset_client()


class FakeProvider:
    def __init__(self, token=None, error=None):
        self.token, self.error = token, error

    async def authorize_redirect(self, request, redirect_uri):
        self.redirect_uri = redirect_uri
        return RedirectResponse("http://kc.test/auth?state=x", status_code=302)

    async def authorize_access_token(self, request):
        if self.error:
            raise self.error
        return self.token

    async def load_server_metadata(self):
        return {"end_session_endpoint": "http://kc.test/logout"}


def token_for(sub="u-1", username="alice", roles=(), groups=None):
    access = {"realm_access": {"roles": list(roles)}}
    userinfo = {"sub": sub, "preferred_username": username, "email": f"{username}@example.com"}
    if groups is not None:
        userinfo["groups"] = groups
    return {"access_token": jwt(access), "id_token": "id.token.here", "userinfo": userinfo}


# ---- claim mapping and provisioning ------------------------------------------

def test_roles_from_realm_client_roles_and_groups():
    token = {
        "access_token": jwt({"realm_access": {"roles": ["offline_access", "platform-admin"]},
                             "resource_access": {"platform": {"roles": ["editor"]},
                                                 "other": {"roles": ["ignored"]}}}),
        "userinfo": {"groups": ["/staff/platform-viewers"]},
    }
    names = oidc.roles_and_groups(token, "platform")
    assert {"platform-admin", "editor", "staff/platform-viewers", "platform-viewers"} <= names
    assert "ignored" not in names


def test_roles_tolerate_opaque_access_tokens():
    assert oidc.roles_and_groups({"access_token": "opaque", "userinfo": {}}, "platform") == set()


def test_provision_creates_and_syncs_admin(db, settings_env):
    from app.models import User
    u = oidc.provision(db, {"sub": "u-1", "preferred_username": "alice"}, {"platform-admin"})
    assert u.auth_source == "oidc" and u.is_admin and u.password_hash is None
    u = oidc.provision(db, {"sub": "u-1", "preferred_username": "alice2"}, set())
    assert u.username == "alice2" and not u.is_admin          # renamed + demoted in Keycloak
    assert db.query(User).count() == 1


def test_provision_never_takes_over_local_accounts(db):
    make_user("admin", admin=True)
    with pytest.raises(oidc.ProvisioningError, match="local account"):
        oidc.provision(db, {"sub": "evil", "preferred_username": "admin"}, {"platform-admin"})


def test_provision_requires_sub_and_username(db):
    with pytest.raises(oidc.ProvisioningError):
        oidc.provision(db, {"preferred_username": "x"}, set())


# ---- login flow ----------------------------------------------------------------

def test_login_page_offers_sso(client, oidc_on):
    html = client.get("/login").text
    assert "Log in with Keycloak" in html and 'href="/auth/oidc/login?next=/"' in html


def test_callback_logs_in_and_remembers_sso(client, oidc_on, monkeypatch):
    fake = FakeProvider(token_for(roles=["platform-admin"]))
    monkeypatch.setattr(oidc, "client", lambda site="internal": fake)
    r = client.get("/auth/oidc/login?next=/users", follow_redirects=False)
    assert r.status_code == 302 and fake.redirect_uri == "http://testserver/auth/oidc/callback"
    r = client.get("/auth/oidc/callback?code=abc&state=x", follow_redirects=False)
    assert r.status_code == 303 and r.headers["location"] == "/users"
    assert client.get("/users").status_code == 200              # admin via Keycloak role
    assert client.cookies.get("platform_login_hint") == "oidc"
    # next visit to /login goes straight to the provider ...
    csrf = csrf_from(client.get("/account").text)
    r = client.post("/logout", data={"csrf": csrf}, follow_redirects=False)
    assert r.headers["location"].startswith("http://kc.test/logout?")
    assert "id_token_hint=id.token.here" in r.headers["location"]
    assert "post_logout_redirect_uri=http%3A%2F%2Ftestserver%2Flogin%3Flogged_out%3D1" in r.headers["location"]
    r = client.get("/login", follow_redirects=False)
    assert r.status_code == 303 and r.headers["location"] == "/auth/oidc/login?next=%2F"
    # ... except right after logging out, or when asking for the local form
    assert client.get("/login?logged_out=1", follow_redirects=False).status_code == 200
    assert client.get("/login?local=1", follow_redirects=False).status_code == 200


def test_viewer_from_keycloak_cannot_open_admin_pages(client, oidc_on, monkeypatch):
    monkeypatch.setattr(oidc, "client", lambda site="internal": FakeProvider(token_for(username="bob")))
    client.get("/auth/oidc/login")
    client.get("/auth/oidc/callback?code=abc&state=x")
    assert client.get("/").status_code == 200
    assert client.get("/users").status_code == 403


def test_provider_error_shows_message(client, oidc_on, monkeypatch):
    from authlib.integrations.starlette_client import OAuthError
    monkeypatch.setattr(oidc, "client", lambda site="internal": FakeProvider(
        error=OAuthError(error="access_denied", description="User cancelled")))
    r = client.get("/auth/oidc/callback?error=access_denied&state=x")
    assert r.status_code == 400 and "User cancelled" in r.text


def test_name_clash_with_local_account_is_refused(client, oidc_on, monkeypatch):
    make_user("admin", admin=True)
    monkeypatch.setattr(oidc, "client", lambda site="internal": FakeProvider(token_for(username="admin", roles=["platform-admin"])))
    r = client.get("/auth/oidc/callback?code=abc&state=x")
    assert r.status_code == 403 and "local account" in r.text
    assert client.get("/users", headers={"Accept": "text/html"}, follow_redirects=False).status_code == 303


def test_sso_session_expires(client, oidc_on, monkeypatch):
    import time
    monkeypatch.setattr(oidc, "client", lambda site="internal": FakeProvider(token_for()))
    client.get("/auth/oidc/callback?code=abc&state=x")
    assert client.get("/").status_code == 200
    real = time.time
    monkeypatch.setattr(time, "time", lambda: real() + oidc_on.oidc_session_hours * 3600 + 5)
    assert client.get("/", headers={"Accept": "text/html"}, follow_redirects=False).status_code == 303


def test_sso_endpoints_404_when_not_configured(client):
    assert client.get("/auth/oidc/login").status_code == 404
    assert client.get("/auth/oidc/callback").status_code == 404


# ---- local accounts as break-glass ----------------------------------------------

@pytest.mark.parametrize("mode,admin_ok,viewer_ok", [("all", True, True), ("admins", True, False),
                                                     ("off", False, False)])
def test_local_login_policy(client, oidc_on, monkeypatch, mode, admin_ok, viewer_ok):
    monkeypatch.setenv("PLATFORM_LOCAL_LOGIN", mode)
    from app.config import get_settings
    get_settings.cache_clear()
    make_user("root", admin=True)
    make_user("viewer")
    for name, expected in (("root", admin_ok), ("viewer", viewer_ok)):
        c = type(client)(client.app)
        page = c.get("/login")
        csrf = re.search(r'"X-CSRF-Token": "([^"]+)"', page.text).group(1)
        r = c.post("/login", data={"username": name, "password": "password123", "csrf": csrf},
                   follow_redirects=False)
        assert (r.status_code == 303) is expected, (mode, name, r.status_code)
    assert ('name="password"' in type(client)(client.app).get("/login?local=1").text) is (mode != "off")


def test_local_login_off_is_ignored_without_sso(client, monkeypatch):
    monkeypatch.setenv("PLATFORM_LOCAL_LOGIN", "off")
    from app.config import get_settings
    get_settings.cache_clear()
    make_user("root", admin=True)
    login(client, "root")


def test_sso_users_have_no_password_controls(client, oidc_on, monkeypatch, db):
    make_user("root", admin=True)
    oidc.provision(db, {"sub": "u-9", "preferred_username": "carol"}, set())
    db.commit()
    csrf = login(client, "root")
    from app.models import User
    carol = db.query(User).filter_by(username="carol").one()
    r = client.post(f"/users/{carol.id}/password", data={"csrf": csrf, "password": "whatever123"})
    assert r.status_code == 400 and "single sign-on" in r.text
    r = client.post(f"/users/{carol.id}/admin", data={"csrf": csrf})
    assert r.status_code == 400 and "Keycloak decides" in r.text
    # an SSO user can't log in with an empty/any password either
    page = client.get("/login?local=1")
    c = type(client)(client.app)
    page = c.get("/login?local=1")
    r = c.post("/login", data={"username": "carol", "password": "", "csrf": csrf_from(page.text)})
    assert r.status_code in (400, 422)
