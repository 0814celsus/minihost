"""The two sites miniHost can answer on.

The internal site is the normal host name (LAN). The public site
(PLATFORM_PUBLIC_SITE_URL) is for people outside: it has its own login through a
second OIDC issuer, serves only what a viewer needs, and only shows projects that
an admin has switched on for the internet. A reverse proxy in front of the public
site should allow the same routes (defence in depth).

People who log in on the public site are stored with auth_source "extern". They
are never admins, publishers or co-owners, don't see "every logged-in user"
projects, and their sessions only work on the public site (and vice versa).
"""

import re

from starlette.requests import HTTPConnection

from app.config import get_settings

INTERNAL = "internal"
PUBLIC = "public"
EXTERN = "extern"   # User.auth_source and ProjectInvite.audience of public-site people

_NAME = r"[a-z0-9][a-z0-9-]*"
# (methods, path pattern) the public site serves; everything else is a 404.
_PUBLIC_ROUTES = [
    ({"GET", "HEAD"}, re.compile(r"/")),
    ({"GET", "HEAD"}, re.compile(r"/healthz")),
    ({"GET", "HEAD"}, re.compile(r"/static/.+")),
    ({"GET", "HEAD"}, re.compile(r"/login")),
    ({"POST"}, re.compile(r"/logout")),
    ({"GET"}, re.compile(r"/auth/oidc/(login|callback)")),
    ({"GET", "HEAD"}, re.compile(r"/auth/verify")),          # Traefik forwardAuth
    ({"GET", "HEAD", "POST", "PUT", "DELETE"}, re.compile(rf"/apps/{_NAME}(/.*)?")),
    ({"GET", "HEAD"}, re.compile(rf"/docs/{_NAME}(/.*)?")),
    ({"GET", "HEAD"}, re.compile(rf"/reports/{_NAME}")),
    ({"GET"}, re.compile(rf"/api/apps/{_NAME}/status")),
    ({"POST"}, re.compile(rf"/api/apps/{_NAME}/start")),
]


def _host_names(value: str | None) -> list[str]:
    """'Example.org:443, other' -> ['example.org', 'other']"""
    out = []
    for part in (value or "").split(","):
        part = part.strip().lower()
        if part.startswith("["):                      # [ipv6]:port
            part = part.split("]", 1)[0] + "]"
        else:
            part = part.split(":", 1)[0]
        if part:
            out.append(part)
    return out


def site_of(request: HTTPConnection) -> str:
    """PUBLIC when the request is for the public host name, else INTERNAL.

    Normal requests carry it in Host; Traefik's forwardAuth calls carry the
    original host in X-Forwarded-Host. Either one naming the public host is
    enough: treating a request as public is only ever stricter.
    """
    public = get_settings().public_site_host
    if not public:
        return INTERNAL
    for header in ("host", "x-forwarded-host"):
        if public in _host_names(request.headers.get(header)):
            return PUBLIC
    return INTERNAL


def public_route_allowed(method: str, path: str) -> bool:
    return any(method in methods and rx.fullmatch(path) for methods, rx in _PUBLIC_ROUTES)


def is_public(request: HTTPConnection) -> bool:
    return site_of(request) == PUBLIC
