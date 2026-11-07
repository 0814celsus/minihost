"""The public site: a second host name with its own OIDC issuer, viewer routes only,
and projects that an admin has switched on for the internet (app/site.py)."""

import pytest
from conftest import csrf_from, login, make_project, make_user
from fastapi.testclient import TestClient
from test_oidc import FakeProvider, jwt, token_for

PUBLIC = "https://portal.example"
ISSUER = "http://kc.test/realms/extern"


@pytest.fixture
def public_on(monkeypatch, settings_env):
    monkeypatch.setenv("PLATFORM_OIDC_ISSUER", "http://kc.test/realms/main")
    monkeypatch.setenv("PLATFORM_OIDC_CLIENT_SECRET", "s3cret")
    monkeypatch.setenv("PLATFORM_PUBLIC_SITE_URL", PUBLIC)
    monkeypatch.setenv("PLATFORM_PUBLIC_OIDC_ISSUER", ISSUER)
    monkeypatch.setenv("PLATFORM_PUBLIC_OIDC_CLIENT_SECRET", "pub-s3cret")
    from app.auth import oidc
    from app.config import get_settings
    get_settings.cache_clear()
    oidc.reset_client()
    yield get_settings()
    oidc.reset_client()


@pytest.fixture
def providers(monkeypatch):
    """One fake OIDC provider per site."""
    from app.auth import oidc
    fakes = {"internal": FakeProvider(), "public": FakeProvider()}
    monkeypatch.setattr(oidc, "client", lambda site="internal": fakes[site])
    return fakes


@pytest.fixture
def pub(public_on, client):
    """A browser on the public host name (same app as `client`, own cookie jar)."""
    return TestClient(client.app, base_url=PUBLIC)


def ext_token(sub="e-1", email="ann@example.org", verified=True, roles=()):
    userinfo = {"sub": sub, "preferred_username": email, "email": email, "email_verified": verified}
    return {"access_token": jwt({"realm_access": {"roles": list(roles)}}), "id_token": "pub.id.token",
            "userinfo": userinfo}


def public_login(pub, providers, **kw):
    providers["public"].token = ext_token(**kw)
    pub.get("/auth/oidc/login")
    return pub.get("/auth/oidc/callback?code=abc&state=x", follow_redirects=False)


def set_internet(name, on=True):
    from app.db import session_scope
    from app.models import Project
    with session_scope() as s:
        s.query(Project).filter_by(name=name).one().internet = on


def share(name, who, role="viewer"):
    from app import sharing
    from app.db import session_scope
    from app.models import Project
    with session_scope() as s:
        return sharing.share(s, s.query(Project).filter_by(name=name).one(), who, role, None)


def user_named(username):
    from app.db import session_scope
    from app.models import User
    with session_scope() as s:
        u = s.query(User).filter_by(username=username).one()
        s.expunge(u)
        return u


def forward_auth(cookie: str | None, uri: str, host="portal.example"):
    """Traefik's forwardAuth call: to the control plane's own address, with the
    browser's cookie and the original host in X-Forwarded-Host."""
    return {"X-Forwarded-Uri": uri, "X-Forwarded-Host": host, "X-Forwarded-Proto": "https",
            **({"Cookie": f"platform_session={cookie}"} if cookie else {})}


def verify(client, cookie, uri, host="portal.example"):
    tc = TestClient(client.app, base_url="http://controlplane:8000")
    return tc.get("/auth/verify", headers=forward_auth(cookie, uri, host), follow_redirects=False)


# ---- gate 1: only viewer routes -------------------------------------------------

@pytest.mark.parametrize("method,path", [
    ("GET", "/users"), ("GET", "/account"), ("GET", "/projects/new"), ("GET", "/projects/sales"),
    ("GET", "/api/v1/projects"), ("GET", "/deployments/1"), ("GET", "/jobs/1"),
    ("POST", "/hooks/deploy/sales"), ("POST", "/login"), ("POST", "/projects"),
    ("POST", "/api/apps/sales/stop"), ("GET", "/reports/Sales"), ("POST", "/account/tokens"),
])
def test_public_site_serves_only_viewer_routes(pub, client, method, path):
    make_project("sales")
    assert pub.request(method, path, follow_redirects=False).status_code == 404


def test_public_login_page_has_no_password_form(pub, client):
    html = pub.get("/login").text
    assert 'href="/auth/oidc/login?next=/"' in html and 'name="password"' not in html
    assert 'name="password"' not in pub.get("/login?local=1").text
    assert pub.get("/healthz").status_code == 200 and pub.get("/static/style.css").status_code == 200
    assert 'name="password"' in client.get("/login?local=1").text          # internal unchanged


# ---- login through the public issuer -------------------------------------------

def test_public_login_creates_extern_viewer(pub, providers):
    r = public_login(pub, providers, roles=["platform-admin", "platform-publisher"])
    assert providers["public"].redirect_uri == f"{PUBLIC}/auth/oidc/callback"
    assert not hasattr(providers["internal"], "redirect_uri")
    assert r.status_code == 303 and r.headers["location"] == "/"
    u = user_named("ann@example.org")
    assert u.auth_source == "extern" and u.external_id == f"{ISSUER}#e-1"
    assert not u.is_admin and not u.is_publisher          # roles from the token are ignored
    html = pub.get("/").text
    assert "ann@example.org" in html and 'href="/account"' not in html and 'href="/users"' not in html


def test_same_sub_in_both_realms_are_two_people(pub, client, providers):
    providers["internal"].token = token_for(sub="same", username="alice")
    client.get("/auth/oidc/login")
    assert client.get("/auth/oidc/callback?code=abc&state=x", follow_redirects=False).status_code == 303
    assert public_login(pub, providers, sub="same").status_code == 303
    assert user_named("alice").external_id == "same"
    assert user_named("ann@example.org").external_id == f"{ISSUER}#same"


def test_name_clash_with_existing_account_is_refused(pub, providers):
    make_user("ann@example.org")
    r = public_login(pub, providers)
    assert r.status_code == 403 and "local account" in r.text


def test_public_logout_ends_the_public_keycloak_session(pub, providers):
    public_login(pub, providers)
    csrf = csrf_from(pub.get("/").text)
    r = pub.post("/logout", data={"csrf": csrf}, follow_redirects=False)
    loc = r.headers["location"]
    assert loc.startswith("http://kc.test/logout?") and "client_id=minihost" in loc
    assert "post_logout_redirect_uri=https%3A%2F%2Fportal.example%2Flogin%3Flogged_out%3D1" in loc


# ---- gate 2: internet flag and explicit shares ------------------------------------

def test_project_needs_internet_flag_and_share(pub, client, providers):
    make_project("sales")
    make_project("other")
    public_login(pub, providers)
    uid = user_named("ann@example.org").id
    from app.db import session_scope
    from app.models import ProjectAccess, Project
    with session_scope() as s:
        s.add(ProjectAccess(user_id=uid, project_id=s.query(Project).filter_by(name="sales").one().id))
    cookie = pub.cookies.get("platform_session")
    # shared, but not switched on for the internet
    assert verify(client, cookie, "/apps/sales/").status_code == 403
    assert pub.get("/reports/sales").status_code == 404
    assert "sales" not in pub.get("/").text
    set_internet("sales")
    r = verify(client, cookie, "/apps/sales/")
    assert r.status_code == 200 and r.headers["x-platform-user"] == "ann@example.org"
    assert verify(client, cookie, "/docs/sales/index.html").status_code == 200
    assert pub.get("/reports/sales").status_code == 200 and "sales" in pub.get("/").text
    # switched on but not shared
    set_internet("other")
    assert verify(client, cookie, "/apps/other/").status_code == 403


def test_all_users_projects_are_not_for_extern_users(pub, client, providers):
    make_project("open", visibility="all_users")
    set_internet("open")
    public_login(pub, providers)
    assert verify(client, pub.cookies.get("platform_session"), "/apps/open/").status_code == 403
    assert "open" not in pub.get("/").text


def test_internal_users_with_grants_cannot_use_the_public_site(pub, client, providers):
    make_user("root", admin=True)
    make_project("sales")
    set_internet("sales")
    login(client, "root")
    internal_cookie = client.cookies.get("platform_session")
    # an internal session (even an admin's) is not valid on the public host
    assert verify(client, internal_cookie, "/apps/sales/").status_code == 401      # = not logged in
    r = pub.get("/", headers={"Cookie": f"platform_session={internal_cookie}", "Accept": "text/html"},
                follow_redirects=False)
    assert r.status_code == 303 and r.headers["location"].startswith("/login")
    # and an extern session is not valid internally
    public_login(pub, providers)
    ext_cookie = pub.cookies.get("platform_session")
    r = TestClient(client.app).get("/", headers={"Cookie": f"platform_session={ext_cookie}",
                                                 "Accept": "text/html"}, follow_redirects=False)
    assert r.status_code == 303
    assert verify(client, ext_cookie, "/apps/sales/", host="testserver").status_code == 401


def test_forwarded_host_cannot_turn_the_public_site_internal(pub):
    r = pub.get("/users", headers={"X-Forwarded-Host": "minihost.internal"})
    assert r.status_code == 404


def test_spoofed_user_header_is_ignored(pub, client, providers):
    make_project("sales")
    set_internet("sales")
    r = TestClient(client.app, base_url="http://controlplane:8000").get(
        "/auth/verify", headers={**forward_auth(None, "/apps/sales/"), "X-Platform-User": "root",
                                 "Accept": "application/json"})
    assert r.status_code == 401 and "x-platform-user" not in r.headers


# ---- invites for people from the internet ----------------------------------------

def test_extern_invite_needs_verified_email(pub, providers):
    make_project("sales")
    set_internet("sales")
    assert share("sales", "extern:Ann@Example.org") == "invited"
    public_login(pub, providers, verified=False)
    assert "sales" not in pub.get("/").text
    # verified at the next login: the invite is claimed
    pub.cookies.clear()
    public_login(pub, providers, verified=True)
    assert "sales" in pub.get("/").text


def test_internal_and_extern_people_with_the_same_email_are_kept_apart(pub, client, providers):
    from app.db import session_scope
    from app.models import User
    with session_scope() as s:
        s.add(User(username="christoph", email="ann@example.org", auth_source="oidc", external_id="u-c"))
    make_project("sales")
    make_project("lan-only")
    set_internet("sales")
    assert share("sales", "extern:ann@example.org") == "invited"     # not granted to christoph
    assert share("lan-only", "ann@example.org") == "granted"          # the internal account
    public_login(pub, providers)
    html = pub.get("/").text
    assert "sales" in html and "lan-only" not in html
    from app import sharing
    from app.models import Project
    with session_scope() as s:
        p = s.query(Project).filter_by(name="lan-only").one()
        assert [m["username"] for m in sharing.members(s, p)] == ["christoph"]
        sales = s.query(Project).filter_by(name="sales").one()
        assert [(m["who"], m["extern"]) for m in sharing.members(s, sales)] == [("extern:ann@example.org", True)]
        # removing the extern share leaves the internal account alone
        assert sharing.unshare(s, sales, "extern:ann@example.org")
        assert sharing.unshare(s, p, "extern:ann@example.org") is False
        assert [m["username"] for m in sharing.members(s, p)] == ["christoph"]


def test_internal_invites_are_not_claimed_by_extern_users(pub, providers):
    make_project("sales")
    set_internet("sales")
    assert share("sales", "ann@example.org") == "invited"             # meant for an internal account
    public_login(pub, providers)
    assert "sales" not in pub.get("/").text


@pytest.mark.parametrize("internet,who,role,error", [
    (False, "extern:ann@example.org", "viewer", "reachable from the internet"),
    (True, "extern:ann@example.org", "coowner", "only be viewers"),
    (True, "extern:ann", "viewer", "by e-mail address"),
])
def test_extern_sharing_rules(client, public_on, internet, who, role, error):
    from app.sharing import SharingError
    make_project("sales")
    set_internet("sales", internet)
    with pytest.raises(SharingError, match=error):
        share("sales", who, role)


def test_only_admins_switch_the_internet_flag(client, public_on):
    from app.db import session_scope
    from app.models import Project, User
    make_user("root", admin=True)
    make_user("pat")
    make_project("sales")
    with session_scope() as s:
        s.query(User).filter_by(username="pat").one().is_publisher = True
        s.query(Project).filter_by(name="sales").one().owner_id = s.query(User).filter_by(username="pat").one().id
    c = TestClient(client.app)
    csrf = login(c, "pat")
    assert 'action="/projects/sales/internet"' not in c.get("/projects/sales").text
    assert c.post("/projects/sales/internet", data={"csrf": csrf, "internet": "on"}).status_code == 403
    csrf = login(client, "root")
    page = client.get("/projects/sales").text
    assert 'action="/projects/sales/internet"' in page
    client.post("/projects/sales/internet", data={"csrf": csrf, "internet": "on"})
    with session_scope() as s:
        assert s.query(Project).filter_by(name="sales").one().internet is True


def test_internet_flag_not_offered_without_public_site(client):
    make_user("root", admin=True)
    make_project("sales")
    csrf = login(client, "root")
    assert 'action="/projects/sales/internet"' not in client.get("/projects/sales").text
    assert client.post("/projects/sales/internet", data={"csrf": csrf, "internet": "on"}).status_code == 400


def test_share_search_offers_extern_people_only_for_internet_projects(client, public_on, monkeypatch):
    from app.auth import directory
    make_user("root", admin=True)
    make_project("sales")
    calls = []

    def fake_search(q, limit=10, key="internal"):
        calls.append(key)
        if key == "extern":
            return [{"username": "ann@example.org", "email": "ann@example.org", "name": "Ann",
                     "source": "extern", "who": "extern:ann@example.org"}]
        return [{"username": "kc-bob", "email": "bob@x.org", "name": "Bob", "source": "realm", "who": "kc-bob"}]
    monkeypatch.setattr(directory, "realm_search", fake_search)
    login(client, "root")
    html = client.get("/projects/sales/share/search?q=an").text
    assert 'value="kc-bob"' in html and "extern:" not in html and "extern" not in calls
    set_internet("sales")
    html = client.get("/projects/sales/share/search?q=an").text
    assert 'value="extern:ann@example.org"' in html and "internet" in html


def test_public_site_off_means_one_site(client, settings_env):
    """Without the settings, every host name is the internal site (as before)."""
    make_user("root", admin=True)
    c = TestClient(client.app, base_url=PUBLIC)
    assert c.get("/login?local=1").status_code == 200 and 'name="password"' in c.get("/login?local=1").text
