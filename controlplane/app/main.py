"""FastAPI application: wiring, startup reconciliation and background workers."""

import logging
import shutil
from contextlib import asynccontextmanager
from pathlib import Path

from fastapi import FastAPI, Request
from fastapi.exceptions import RequestValidationError
from fastapi.responses import JSONResponse, PlainTextResponse, RedirectResponse
from fastapi.staticfiles import StaticFiles
from sqlalchemy import select
from starlette.exceptions import HTTPException
from starlette.middleware.sessions import SessionMiddleware
from starlette.requests import HTTPConnection

from app.auth.sessions import SESSION_COOKIE, LoginRequired, login_redirect_url
from app.config import get_settings
from app.db import init_engine, run_migrations, session_scope, utcnow
from app.models import Deployment
from app.site import PUBLIC, public_route_allowed, site_of
from app.web import routes_api, routes_auth, routes_content, routes_projects, routes_users
from app.web.templating import render

log = logging.getLogger("platform")


def _startup() -> None:
    from app.projects import deploy
    from app.runtime import apps, docker_client, jobs

    docker_client.ensure_network()
    for leftover in get_settings().builds_dir.iterdir():  # from deploys interrupted by a restart
        shutil.rmtree(leftover, ignore_errors=True)
    with session_scope() as db:
        for d in db.scalars(select(Deployment).where(Deployment.status.in_(deploy.ACTIVE_STATUSES))):
            d.status, d.error, d.finished_at = "failed", "interrupted by a control-plane restart", utcnow()
    apps.reconcile()
    jobs.reconcile()
    s = get_settings()
    jobs.start_scheduler(extra_jobs=[
        (apps.reap, s.reaper_interval_seconds, "reaper"),
        (deploy.poll_all, 60, "poller"),
    ])


class PublicSiteRoutes:
    """On the public site, answer 404 for everything a viewer doesn't need: no admin
    pages, API, webhooks or local password login (app/site.py has the list)."""

    def __init__(self, app):
        self.app = app

    async def __call__(self, scope, receive, send):
        if scope["type"] in ("http", "websocket"):
            conn = HTTPConnection(scope)
            method = scope.get("method", "GET")
            if site_of(conn) == PUBLIC and not public_route_allowed(method, conn.url.path):
                if scope["type"] == "websocket":
                    await send({"type": "websocket.close", "code": 1008})
                    return
                await PlainTextResponse("Not found", status_code=404)(scope, receive, send)
                return
        await self.app(scope, receive, send)


def create_app(background: bool = True) -> FastAPI:
    s = get_settings()

    @asynccontextmanager
    async def lifespan(_app: FastAPI):
        s.ensure_dirs()
        init_engine()
        run_migrations()
        if background:
            _startup()
        yield
        if background:
            from app.runtime import jobs
            jobs.shutdown()

    app = FastAPI(title="miniHost", lifespan=lifespan, docs_url=None, redoc_url=None)
    app.add_middleware(SessionMiddleware, secret_key=s.secret_key, session_cookie=SESSION_COOKIE,
                       max_age=s.session_max_age_days * 86400, same_site="lax",
                       https_only=s.cookie_secure)
    app.add_middleware(PublicSiteRoutes)  # outermost: runs before the session is read
    app.mount("/static", StaticFiles(directory=Path(__file__).parent / "web" / "static"), name="static")

    @app.get("/healthz", include_in_schema=False)
    def healthz():
        return {"ok": True}

    app.include_router(routes_api.router)
    app.include_router(routes_auth.router)
    app.include_router(routes_users.router)
    app.include_router(routes_projects.router)
    app.include_router(routes_content.router)

    @app.exception_handler(LoginRequired)
    async def _login_required(request: Request, exc: LoginRequired):
        if "text/html" in request.headers.get("accept", ""):
            return RedirectResponse(login_redirect_url(exc.next_url), status_code=303)
        return JSONResponse({"detail": "Login required"}, status_code=401)

    @app.exception_handler(HTTPException)
    async def _http_error(request: Request, exc: HTTPException):
        if "text/html" in request.headers.get("accept", ""):
            titles = {400: "Something's not right", 403: "Not allowed", 404: "Not found"}
            return render(request, "message.html", status_code=exc.status_code,
                          title=titles.get(exc.status_code, "Error"), message=str(exc.detail))
        return JSONResponse({"detail": exc.detail}, status_code=exc.status_code)

    @app.exception_handler(RequestValidationError)
    async def _validation_error(request: Request, exc: RequestValidationError):
        missing = ", ".join(str(e["loc"][-1]) for e in exc.errors())
        if "text/html" in request.headers.get("accept", ""):
            return render(request, "message.html", status_code=422, title="Missing or invalid input",
                          message=f"Check these fields: {missing}")
        return JSONResponse({"detail": exc.errors()}, status_code=422)

    return app


logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s: %(message)s")
app = create_app()
