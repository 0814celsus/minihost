#!/usr/bin/env python3
"""Check single sign-on end to end, the way a browser does it (stdlib only).

    scripts/oidc_smoke.py --base http://platform.internal --user alice --password ... [--admin]

Logs in through Keycloak's login form, checks the resulting role, opens a docs
page through forwardAuth, logs out (which must also end the Keycloak session)
and checks that the next login asks for credentials again.
"""

import argparse
import html
import http.cookiejar
import re
import sys
import urllib.error
import urllib.parse
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


class Browser:
    def __init__(self):
        self.jar = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar), NoRedirect())

    def open(self, url, data=None):
        body = urllib.parse.urlencode(data).encode() if data is not None else None
        req = urllib.request.Request(url, data=body, headers={"Accept": "text/html"})
        try:
            with self.opener.open(req, timeout=30) as r:
                return r.status, r.headers, r.read().decode(errors="replace"), r.url
        except urllib.error.HTTPError as e:
            return e.code, e.headers, e.read().decode(errors="replace"), url

    def follow(self, url, data=None, max_hops=10):
        """Request and follow redirects; returns the final (status, headers, body, url)."""
        status, headers, body, _ = self.open(url, data)
        for _ in range(max_hops):
            if status not in (301, 302, 303, 307) or "Location" not in headers:
                break
            url = urllib.parse.urljoin(url, headers["Location"])
            status, headers, body, _ = self.open(url)
        return status, headers, body, url


def check(cond, what):
    print(("  ok   " if cond else "  FAIL ") + what)
    if not cond:
        sys.exit(1)


def skip_kerberos(b: Browser, page: str, page_url: str):
    """Realms with Kerberos (e.g. FreeIPA federation) first answer with a page that
    auto-submits to the password form when the browser has no ticket."""
    m = re.search(r'<FORM METHOD="POST" ACTION="([^"]+)"', page, re.IGNORECASE)
    if "kc-form-login" not in page and m:
        return b.follow(urllib.parse.urljoin(page_url, html.unescape(m.group(1))), {})[2:]
    return page, page_url


def keycloak_login(b: Browser, page: str, page_url: str, user: str, password: str):
    page, page_url = skip_kerberos(b, page, page_url)
    m = re.search(r'<form[^>]*id="kc-form-login"[^>]*action="([^"]+)"', page)
    check(m is not None, "Keycloak shows its login form")
    action = urllib.parse.urljoin(page_url, html.unescape(m.group(1)))
    return b.follow(action, {"username": user, "password": password, "credentialId": ""})


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True)
    ap.add_argument("--user", required=True)
    ap.add_argument("--password", required=True)
    ap.add_argument("--admin", action="store_true", help="expect the user to be an admin")
    ap.add_argument("--docs", default=None, help="a /docs/<project>/ path the user should (not) see")
    args = ap.parse_args()
    base = args.base.rstrip("/")
    b = Browser()

    status, _, page, url = b.follow(f"{base}/login")
    check("Log in with" in page or "kc-form-login" in page, "platform login page offers single sign-on")
    status, _, page, url = b.follow(f"{base}/auth/oidc/login?next=/account")
    status, _, page, url = keycloak_login(b, page, url, args.user, args.password)
    check(status == 200 and url == f"{base}/account" and args.user in page,
          f"logged in through Keycloak as {args.user}, back on {url}")
    is_admin = b.open(f"{base}/users")[0] == 200
    check(is_admin == args.admin, f"role from Keycloak: {'admin' if is_admin else 'viewer'}")
    if args.docs:
        s = b.open(base + args.docs)[0]
        check(s == (200 if args.admin else 403), f"forwardAuth on {args.docs}: {s}")

    csrf = re.search(r'name="csrf" value="([^"]+)"', page).group(1)
    status, _, page, url = b.follow(f"{base}/logout", {"csrf": csrf})
    check(url.startswith(f"{base}/login?logged_out=1"), "logout ends at the platform login page")
    check(b.open(f"{base}/account")[0] in (303, 401), "platform session is gone")
    status, _, page, url = b.follow(f"{base}/login")
    page, url = skip_kerberos(b, page, url)
    check("kc-form-login" in page, "Keycloak session ended too (asks for the password again)")
    print("single sign-on works")


if __name__ == "__main__":
    main()
