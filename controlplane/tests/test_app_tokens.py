"""Viewers' access tokens for apps with `[app] forward_access_token = true`."""

import json
import threading
import time
from datetime import timedelta

import pytest
from conftest import login, make_user
from test_oidc import FakeProvider, jwt

from app.auth import app_tokens, oidc


@pytest.fixture
def sso(monkeypatch, settings_env):
    """Single sign-on on, and the server forwards access tokens."""
    monkeypatch.setenv("PLATFORM_OIDC_ISSUER", "http://kc.test/realms/main")
    monkeypatch.setenv("PLATFORM_OIDC_CLIENT_SECRET", "s3cret")
    monkeypatch.setenv("PLATFORM_FORWARD_ACCESS_TOKENS", "true")
    from app.config import get_settings
    get_settings.cache_clear()
    oidc.reset_client()
    yield get_settings()
    oidc.reset_client()


def access_jwt(username="alice", n=1):
    return jwt({"preferred_username": username, "aud": ["postgres-validator"], "n": n})


def kc_token(username="alice", n=1, expires_in=300, refresh="refresh-1"):
    t = {"access_token": access_jwt(username, n), "expires_in": expires_in, "id_token": "id.token.here",
         "userinfo": {"sub": f"sub-{username}", "preferred_username": username,
                      "email": f"{username}@example.com"}}
    if refresh:
        t["refresh_token"] = refresh
    return t


def sso_login(client, monkeypatch, token):
    monkeypatch.setattr(oidc, "client", lambda site="internal": FakeProvider(token))
    r = client.get("/auth/oidc/callback?code=abc&state=x", follow_redirects=False)
    assert r.status_code == 303, r.text


def make_app_project(name, forward=True, visibility="all_users"):
    """A project whose live deployment has an [app] that asks for the token (or not)."""
    from app.db import session_scope
    from app.models import Deployment, Project
    manifest = {"runtime": "r", "docs": [], "jobs": [], "env": {},
                "app": {"entrypoint": "app.R", "command": None, "port": 3838, "idle_timeout": 1800,
                        "memory": "2g", "forward_access_token": forward}}
    with session_scope() as s:
        p = Project(name=name, git_url="/nowhere.git", webhook_secret="x", visibility=visibility)
        s.add(p)
        s.flush()
        d = Deployment(project_id=p.id, status="success", manifest_json=json.dumps(manifest))
        s.add(d)
        s.flush()
        p.current_deployment_id = d.id


def verify(client, uri, html=True):
    headers = {"X-Forwarded-Uri": uri, "X-Forwarded-Host": "minihost.test", "X-Forwarded-Proto": "https"}
    if html:
        headers["Accept"] = "text/html"
    return client.get("/auth/verify", headers=headers, follow_redirects=False)


def token_rows():
    from app.db import session_scope
    from app.models import OidcToken
    with session_scope() as s:
        return s.query(OidcToken).all()


def expire_access_token(seconds_left):
    """Move the stored access token's expiry to now + seconds_left."""
    from app.db import session_scope, utcnow
    from app.models import OidcToken
    with session_scope() as s:
        for row in s.query(OidcToken):
            row.expires_at = utcnow() + timedelta(seconds=seconds_left)


class FakeRefresh:
    def __init__(self, result=None, error=None, delay=0.0):
        self.result, self.error, self.delay, self.calls = result, error, delay, []

    def __call__(self, site, refresh_token):
        self.calls.append(refresh_token)
        time.sleep(self.delay)
        if self.error:
            raise self.error
        return self.result


# ---- login and logout ------------------------------------------------------------

def test_login_keeps_tokens_encrypted(client, sso, monkeypatch):
    sso_login(client, monkeypatch, kc_token())
    [row] = token_rows()
    assert row.site == "internal" and row.refresh_token_enc
    assert "refresh-1" not in row.refresh_token_enc and access_jwt() not in row.access_token_enc


def test_nothing_is_kept_when_the_server_does_not_forward(client, sso, monkeypatch):
    monkeypatch.setenv("PLATFORM_FORWARD_ACCESS_TOKENS", "false")
    from app.config import get_settings
    get_settings.cache_clear()
    sso_login(client, monkeypatch, kc_token())
    assert token_rows() == []


def test_logout_and_new_login_drop_the_old_tokens(client, sso, monkeypatch):
    from conftest import csrf_from
    sso_login(client, monkeypatch, kc_token())
    first = token_rows()[0].id
    sso_login(client, monkeypatch, kc_token(n=2))       # e.g. the re-login forward_auth asks for
    assert [r.id for r in token_rows()] != [first] and len(token_rows()) == 1
    client.post("/logout", data={"csrf": csrf_from(client.get("/account").text)})
    assert token_rows() == []


def test_expired_sessions_are_purged_at_the_next_login(client, sso, monkeypatch):
    from app.db import session_scope, utcnow
    from app.models import OidcToken
    sso_login(client, monkeypatch, kc_token("alice"))
    with session_scope() as s:
        s.query(OidcToken).one().session_expires_at = utcnow() - timedelta(minutes=1)
    other = type(client)(client.app)
    sso_login(other, monkeypatch, kc_token("bob"))
    from app.models import User
    with session_scope() as s:
        bob = s.query(User).filter_by(username="bob").one().id
    assert [r.user_id for r in token_rows()] == [bob]


# ---- forwardAuth -------------------------------------------------------------------

def test_app_that_asks_gets_the_viewers_token(client, sso, monkeypatch):
    make_app_project("lake")
    sso_login(client, monkeypatch, kc_token())
    r = verify(client, "/apps/lake/")
    assert r.status_code == 200
    assert r.headers["x-platform-access-token"] == access_jwt()
    assert r.headers["x-platform-user"] == "alice"


def test_other_apps_and_docs_get_an_empty_header(client, sso, monkeypatch):
    make_app_project("plain", forward=False)
    make_app_project("lake")
    sso_login(client, monkeypatch, kc_token())
    # always sent, so Traefik overwrites a header the client may have set
    assert verify(client, "/apps/plain/").headers["x-platform-access-token"] == ""
    assert verify(client, "/docs/lake/report/").headers["x-platform-access-token"] == ""


def test_server_switch_off_means_no_token_even_if_the_app_asks(client, sso, monkeypatch):
    make_app_project("lake")
    sso_login(client, monkeypatch, kc_token())
    monkeypatch.setenv("PLATFORM_FORWARD_ACCESS_TOKENS", "false")
    from app.config import get_settings
    get_settings.cache_clear()
    r = verify(client, "/apps/lake/")
    assert r.status_code == 200 and r.headers["x-platform-access-token"] == ""


def test_local_account_gets_an_empty_header_not_a_login_loop(client, sso):
    make_user("root", admin=True)
    make_app_project("lake")
    login(client, "root")
    r = verify(client, "/apps/lake/")
    assert r.status_code == 200 and r.headers["x-platform-access-token"] == ""


def test_token_is_renewed_shortly_before_it_expires(client, sso, monkeypatch):
    make_app_project("lake")
    sso_login(client, monkeypatch, kc_token())
    fake = FakeRefresh({"access_token": access_jwt(n=2), "expires_in": 300, "refresh_token": "refresh-2"})
    monkeypatch.setattr(app_tokens, "_refresh", fake)
    expire_access_token(30)                               # inside the refresh margin
    assert verify(client, "/apps/lake/").headers["x-platform-access-token"] == access_jwt(n=2)
    assert fake.calls == ["refresh-1"]
    assert verify(client, "/apps/lake/").headers["x-platform-access-token"] == access_jwt(n=2)
    assert fake.calls == ["refresh-1"]                    # fresh again: no second refresh
    expire_access_token(30)
    verify(client, "/apps/lake/")
    assert fake.calls == ["refresh-1", "refresh-2"]       # the rotated refresh token is used


def test_session_ended_at_the_provider_sends_the_browser_to_log_in_again(client, sso, monkeypatch):
    make_app_project("lake")
    sso_login(client, monkeypatch, kc_token())
    fake = FakeRefresh(error=app_tokens.RefreshRejected("invalid_grant"))
    monkeypatch.setattr(app_tokens, "_refresh", fake)
    expire_access_token(30)
    # still valid for 30 s: handed out, and the refused refresh token isn't tried again
    assert verify(client, "/apps/lake/").headers["x-platform-access-token"] == access_jwt()
    verify(client, "/apps/lake/")
    assert len(fake.calls) == 1
    expire_access_token(-1)
    r = verify(client, "/apps/lake/x?y=1")
    assert r.status_code == 302
    assert r.headers["location"] == "https://minihost.test/auth/oidc/login?next=%2Fapps%2Flake%2Fx%3Fy%3D1"
    # requests that aren't page loads (websocket, XHR) pass, without a token
    r = verify(client, "/apps/lake/websocket/", html=False)
    assert r.status_code == 200 and r.headers["x-platform-access-token"] == ""


def test_provider_unreachable_keeps_the_refresh_token(client, sso, monkeypatch):
    import httpx
    make_app_project("lake")
    sso_login(client, monkeypatch, kc_token())
    fake = FakeRefresh(error=httpx.ConnectError("down"))
    monkeypatch.setattr(app_tokens, "_refresh", fake)
    expire_access_token(30)
    assert verify(client, "/apps/lake/").headers["x-platform-access-token"] == access_jwt()
    verify(client, "/apps/lake/")
    assert len(fake.calls) == 2                           # tried again next time
    assert token_rows()[0].refresh_token_enc


def test_login_from_before_tokens_were_kept_is_renewed(client, sso, monkeypatch):
    make_app_project("lake")
    monkeypatch.setenv("PLATFORM_FORWARD_ACCESS_TOKENS", "false")
    from app.config import get_settings
    get_settings.cache_clear()
    sso_login(client, monkeypatch, kc_token())
    monkeypatch.setenv("PLATFORM_FORWARD_ACCESS_TOKENS", "true")
    get_settings.cache_clear()
    r = verify(client, "/apps/lake/")
    assert r.status_code == 302 and "/auth/oidc/login?next=%2Fapps%2Flake%2F" in r.headers["location"]
    sso_login(client, monkeypatch, kc_token())
    assert verify(client, "/apps/lake/").headers["x-platform-access-token"] == access_jwt()


def test_without_refresh_token_the_token_is_used_until_it_expires(client, sso, monkeypatch):
    make_app_project("lake")
    sso_login(client, monkeypatch, kc_token(expires_in=45, refresh=None))   # inside the margin
    assert verify(client, "/apps/lake/").headers["x-platform-access-token"] == access_jwt()


# ---- the token store itself ----------------------------------------------------------

def test_a_session_id_only_works_for_its_own_user(client, sso, monkeypatch):
    sso_login(client, monkeypatch, kc_token())
    [row] = token_rows()
    assert app_tokens.access_token(row.id, row.user_id) == access_jwt()
    assert app_tokens.access_token(row.id, row.user_id + 1) is None
    assert app_tokens.access_token(None, row.user_id) is None


def test_parallel_requests_refresh_only_once(client, sso, monkeypatch):
    sso_login(client, monkeypatch, kc_token())
    [row] = token_rows()
    fake = FakeRefresh({"access_token": access_jwt(n=2), "expires_in": 300}, delay=0.2)
    monkeypatch.setattr(app_tokens, "_refresh", fake)
    expire_access_token(10)
    results = []
    threads = [threading.Thread(target=lambda: results.append(app_tokens.access_token(row.id, row.user_id)))
               for _ in range(5)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    assert results == [access_jwt(n=2)] * 5 and len(fake.calls) == 1
    assert token_rows()[0].refresh_token_enc                 # kept when the provider sends none


def test_expiry_prefers_expires_in_then_expires_at_then_the_jwt():
    from datetime import UTC, datetime
    now = datetime(2026, 12, 4, 12, 0, 0)
    assert app_tokens._expiry({"expires_in": 300}, now) == now + timedelta(seconds=300)
    at = int(datetime(2026, 12, 4, 13, 0, 0, tzinfo=UTC).timestamp())
    assert app_tokens._expiry({"expires_at": at}, now) == datetime(2026, 12, 4, 13, 0, 0)
    assert app_tokens._expiry({"access_token": jwt({"exp": at})}, now) == datetime(2026, 12, 4, 13, 0, 0)
    assert app_tokens._expiry({"access_token": "opaque"}, now) == now


def test_refresh_posts_the_refresh_grant_with_client_credentials(sso, monkeypatch):
    import httpx
    seen = {}

    def handler(request: httpx.Request):
        if request.url.path.endswith("/openid-configuration"):
            return httpx.Response(200, json={"token_endpoint": "http://kc.test/token"})
        seen["body"] = dict(httpx.QueryParams(request.content.decode()))
        if seen["body"]["refresh_token"] == "dead":
            return httpx.Response(400, json={"error": "invalid_grant"})
        return httpx.Response(200, json={"access_token": "new", "expires_in": 300})

    transport = httpx.MockTransport(handler)
    monkeypatch.setattr(app_tokens.httpx, "get", lambda url, **kw: httpx.Client(transport=transport).get(url))
    monkeypatch.setattr(app_tokens.httpx, "post",
                        lambda url, data, **kw: httpx.Client(transport=transport).post(url, data=data))
    app_tokens._token_endpoints.clear()
    assert app_tokens._refresh("internal", "rt")["access_token"] == "new"
    assert seen["body"] == {"grant_type": "refresh_token", "refresh_token": "rt",
                            "client_id": "platform", "client_secret": "s3cret"}
    with pytest.raises(app_tokens.RefreshRejected):
        app_tokens._refresh("internal", "dead")
    app_tokens._token_endpoints.clear()
