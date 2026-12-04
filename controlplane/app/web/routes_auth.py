"""Login, logout, own account, and the forwardAuth endpoint used by Traefik."""

import logging
import time
from urllib.parse import quote, urlencode

import httpx
from authlib.integrations.starlette_client import OAuthError
from fastapi import APIRouter, Depends, Form, HTTPException, Request, Response
from fastapi.responses import RedirectResponse
from sqlalchemy import select
from sqlalchemy.orm import Session

from app.auth import app_tokens, oidc
from app.auth.access import can_create, decide
from app.auth.tokens import create_token
from app.auth.passwords import (DUMMY_HASH, MIN_PASSWORD_LENGTH, hash_password,
                                verify_password)
from app.auth.sessions import (LOGIN_HINT_COOKIE, current_user, log_in, log_out, require_user,
                               verify_csrf)
from app.config import get_settings
from app.db import get_db, session_scope, utcnow
from app.models import ApiToken, User
from app.runtime import apps
from app.site import PUBLIC, site_of
from app.web.templating import render

log = logging.getLogger(__name__)
router = APIRouter()


def safe_next(next_url: str | None) -> str:
    """Only allow local redirects after login (no open redirect)."""
    if not next_url or not next_url.startswith("/") or next_url.startswith("//") or "\\" in next_url:
        return "/"
    return next_url


def public_base(request: Request) -> str:
    """Base URL for redirects back to us, on the site the request came in on."""
    s = get_settings()
    if site_of(request) == PUBLIC:
        return s.public_site_url.rstrip("/")
    return (s.public_url or str(request.base_url)).rstrip("/")


def local_login_mode(request: Request | None = None) -> str:
    """Restricting local logins only applies while single sign-on is configured,
    so a missing OIDC setting can never lock everyone out. The public site never
    offers local accounts."""
    if request is not None and site_of(request) == PUBLIC:
        return "off"
    s = get_settings()
    return s.local_login if s.oidc_enabled else "all"


def local_login_allowed(user: User) -> bool:
    mode = local_login_mode()
    return mode == "all" or (mode == "admins" and user.is_admin)


def _login_page(request: Request, next_url: str, error: str | None = None, status_code: int = 200,
                show_local: bool = False):
    s = get_settings()
    site = site_of(request)
    sso = oidc.provider(site).enabled
    return render(request, "login.html", status_code=status_code, next=next_url, error=error,
                  oidc_enabled=sso, oidc_label="Log in" if site == PUBLIC else s.oidc_button_label,
                  local_enabled=local_login_mode(request) != "off",
                  local_open=show_local or not sso)


@router.get("/login")
def login_form(request: Request, next: str = "/", local: bool = False, logged_out: bool = False,
               user: User | None = Depends(current_user)):
    if user is not None:
        return RedirectResponse(safe_next(next), status_code=303)
    if (oidc.provider(site_of(request)).enabled and request.cookies.get(LOGIN_HINT_COOKIE) == "oidc"
            and not local and not logged_out):
        # this browser uses single sign-on: skip the login page
        return RedirectResponse("/auth/oidc/login?next=" + quote(safe_next(next), safe=""), status_code=303)
    return _login_page(request, safe_next(next), show_local=local)


@router.post("/login", dependencies=[Depends(verify_csrf)])
def login(request: Request, username: str = Form(...), password: str = Form(...),
          next: str = Form("/"), db: Session = Depends(get_db, scope="function")):
    if site_of(request) == PUBLIC:
        raise HTTPException(404, "Not found")
    user = db.scalar(select(User).where(User.username == username.strip()))
    ok = verify_password(user.password_hash if user else DUMMY_HASH, password) and user is not None
    if not ok:
        time.sleep(0.5)
        return _login_page(request, safe_next(next), "Wrong username or password.", 400, show_local=True)
    if not local_login_allowed(user):
        return _login_page(request, safe_next(next), "Password login is disabled for this account; "
                           "use single sign-on.", 403, show_local=True)
    log_in(request, user)
    user.last_login_at = utcnow()
    return RedirectResponse(safe_next(next), status_code=303)


@router.get("/auth/oidc/login")
async def oidc_login(request: Request, next: str = "/"):
    site = site_of(request)
    if not oidc.provider(site).enabled:
        raise HTTPException(404, "Single sign-on is not configured")
    request.session["oidc_next"] = safe_next(next)
    try:
        return await oidc.client(site).authorize_redirect(request, public_base(request) + "/auth/oidc/callback")
    except (httpx.HTTPError, ValueError) as e:
        log.warning("OIDC provider unreachable: %s", e)
        hint = "" if site == PUBLIC else ", or use a local account"
        return _login_page(request, safe_next(next), "The single sign-on server can't be reached right "
                           f"now. Try again later{hint}.", 502, show_local=True)


@router.get("/auth/oidc/callback")
async def oidc_callback(request: Request):
    s = get_settings()
    site = site_of(request)
    prov = oidc.provider(site)
    if not prov.enabled:
        raise HTTPException(404, "Single sign-on is not configured")
    next_url = safe_next(request.session.get("oidc_next"))
    try:
        token = await oidc.client(site).authorize_access_token(request)
    except OAuthError as e:
        log.info("OIDC login failed: %s %s", e.error, e.description)
        return _login_page(request, next_url, f"Single sign-on failed: {e.description or e.error}", 400)
    except httpx.HTTPError as e:
        log.warning("OIDC token request failed: %s", e)
        return _login_page(request, next_url, "The single sign-on server can't be reached right now.", 502)
    roles = oidc.roles_and_groups(token, prov.client_id)
    tsid = None
    try:
        with session_scope() as db:
            user = oidc.provision(db, token.get("userinfo") or {}, roles, site)
            if s.forward_access_tokens:   # for apps that get the viewer's access token
                tsid = app_tokens.store(db, user, token, site, prov.session_hours * 3600)
    except oidc.ProvisioningError as e:
        return _login_page(request, next_url, str(e), 403)
    app_tokens.discard(request.session.get(app_tokens.SESSION_KEY))  # of a session this replaces
    log_in(request, user, via="oidc", id_token=token.get("id_token"),
           max_age_seconds=prov.session_hours * 3600)
    if tsid:
        request.session[app_tokens.SESSION_KEY] = tsid
    response = RedirectResponse(next_url, status_code=303)
    response.set_cookie(LOGIN_HINT_COOKIE, "oidc", max_age=365 * 86400, httponly=True,
                        samesite="lax", secure=s.cookie_secure)
    return response


@router.post("/logout", dependencies=[Depends(verify_csrf)])
async def logout(request: Request):
    site = site_of(request)
    prov = oidc.provider(site)
    via, id_token = request.session.get("via"), request.session.get("idt")
    app_tokens.discard(request.session.get(app_tokens.SESSION_KEY))
    log_out(request)
    done = "/login?logged_out=1"
    if via == "oidc" and prov.enabled:
        # end the Keycloak session too, otherwise the next visit logs straight back in
        try:
            end = (await oidc.client(site).load_server_metadata()).get("end_session_endpoint")
        except (httpx.HTTPError, ValueError):
            end = None
        if end:
            params = {"client_id": prov.client_id, "post_logout_redirect_uri": public_base(request) + done}
            if id_token:
                params["id_token_hint"] = id_token
            return RedirectResponse(f"{end}?{urlencode(params)}", status_code=303)
    return RedirectResponse(done, status_code=303)


def _account_page(request: Request, user: User, db: Session, status_code: int = 200, **ctx):
    tokens = db.scalars(select(ApiToken).where(ApiToken.user_id == user.id)
                        .order_by(ApiToken.id.desc())).all() if can_create(user) else []
    ctx.setdefault("message", None)
    ctx.setdefault("error", None)
    return render(request, "account.html", status_code=status_code, account=user, tokens=tokens,
                  can_use_api=can_create(user),
                  new_token=ctx.pop("new_token", None), api_base=public_base(request), **ctx)


@router.get("/account")
def account(request: Request, user: User = Depends(require_user), db: Session = Depends(get_db, scope="function")):
    return _account_page(request, user, db)


@router.post("/account/tokens", dependencies=[Depends(verify_csrf)])
def create_api_token(request: Request, name: str = Form("token"), days: str = Form("90"),
                     user: User = Depends(require_user), db: Session = Depends(get_db, scope="function")):
    if not can_create(user):
        raise HTTPException(403, "API tokens are for admins and publishers")
    plain, _ = create_token(db, user, name, int(days) if days.isdigit() and int(days) > 0 else None)
    return _account_page(request, user, db, new_token=plain,
                         message="Token created. Copy it now; it won't be shown again.")


@router.post("/account/tokens/{token_id}/delete", dependencies=[Depends(verify_csrf)])
def revoke_api_token(token_id: int, user: User = Depends(require_user),
                     db: Session = Depends(get_db, scope="function")):
    t = db.get(ApiToken, token_id)
    if t is not None and t.user_id == user.id:
        db.delete(t)
    return RedirectResponse("/account#tokens", status_code=303)


@router.post("/account/password", dependencies=[Depends(verify_csrf)])
def change_password(request: Request, current: str = Form(...), new: str = Form(...),
                    confirm: str = Form(...), user: User = Depends(require_user),
                    db: Session = Depends(get_db, scope="function")):
    error = None
    if user.is_external:
        error = "Your account is managed by single sign-on; change your password there."
    elif not verify_password(user.password_hash, current):
        error = "Your current password is wrong."
    elif new != confirm:
        error = "The new passwords don't match."
    elif len(new) < MIN_PASSWORD_LENGTH:
        error = f"Use at least {MIN_PASSWORD_LENGTH} characters."
    if error:
        return _account_page(request, user, db, status_code=400, error=error)
    user = db.merge(user)
    user.password_hash = hash_password(new)
    user.session_version += 1
    db.flush()
    log_in(request, user)
    return _account_page(request, user, db, message="Password changed.")


def _browser_redirect(request: Request, path: str) -> RedirectResponse:
    """Traefik resolves a relative Location against the auth server's URL, so
    send the browser an absolute URL on the host it asked for."""
    host = request.headers.get("x-forwarded-host")
    proto = request.headers.get("x-forwarded-proto", "http")
    return RedirectResponse(f"{proto}://{host}{path}" if host else path, status_code=302)


@router.get("/auth/verify")
def forward_auth(request: Request, user: User | None = Depends(current_user),
                 db: Session = Depends(get_db, scope="function")):
    """Traefik forwardAuth: decides access to /apps/<p>/ and /docs/<p>/."""
    uri = request.headers.get("x-forwarded-uri", "")
    wants_html = "text/html" in request.headers.get("accept", "")
    d = decide(db, user, uri, wants_html, site_of(request))
    if d.status == 200:
        if d.kind == "apps":
            apps.record_request(d.project)
        token = ""
        if d.forward_token:
            token = app_tokens.access_token(request.session.get(app_tokens.SESSION_KEY), user.id) or ""
            if not token and wants_html and request.session.get("via") == "oidc":
                # The app needs the viewer's access token, but this session has none
                # (logged in before it was kept, or the provider's session ended):
                # log in again, which is silent while the Keycloak session is alive.
                return _browser_redirect(request, "/auth/oidc/login?next=" + quote(uri, safe=""))
        # All headers are always sent (possibly empty), so Traefik replaces
        # whatever a client put there (authResponseHeaders in traefik/dynamic.yml).
        return Response(status_code=200, headers={"X-Platform-User": d.user or "",
                                                  "X-Platform-Email": d.email or "",
                                                  "X-Platform-Access-Token": token})
    if d.status == 302:
        return _browser_redirect(request, d.location)
    text = {401: "Login required", 403: "Forbidden", 404: "Not found"}[d.status]
    return Response(text, status_code=d.status, media_type="text/plain")
