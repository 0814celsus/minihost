"""Admin command line.

    python -m app.cli create-user <username> [--admin]   (prompts for a password)
    python -m app.cli set-password <username>
    python -m app.cli backup [<dir>]
    python -m app.cli create-token <username> <name> [--days N]   (prints the token once)
"""

import argparse
import getpass
import os
import sqlite3
import sys
import tarfile
from datetime import datetime

from sqlalchemy import select

from app.auth.passwords import hash_password
from app.config import get_settings
from app.db import init_engine, run_migrations, session_scope
from app.models import User


def _password(args) -> str:
    pw = os.environ.get("PLATFORM_NEW_PASSWORD") or getpass.getpass("Password: ")
    if not os.environ.get("PLATFORM_NEW_PASSWORD") and pw != getpass.getpass("Repeat: "):
        sys.exit("Passwords don't match.")
    return hash_password(pw)


def create_user(args) -> None:
    with session_scope() as db:
        if db.scalar(select(User).where(User.username == args.username)):
            sys.exit(f"User {args.username} already exists.")
        db.add(User(username=args.username, password_hash=_password(args), is_admin=args.admin))
    print(f"Created {'admin' if args.admin else 'user'} {args.username}.")


def set_password(args) -> None:
    with session_scope() as db:
        u = db.scalar(select(User).where(User.username == args.username))
        if u is None:
            sys.exit(f"No user {args.username}.")
        u.password_hash = _password(args)
        u.session_version += 1
    print(f"Password for {args.username} changed.")


def create_api_token(args) -> None:
    from app.auth.tokens import create_token
    with session_scope() as db:
        u = db.scalar(select(User).where(User.username == args.username))
        if u is None or not (u.is_admin or u.is_publisher):
            sys.exit(f"No admin or publisher called {args.username}.")
        plain, _ = create_token(db, u, args.name, args.days or None)
    print(plain)


def backup(args) -> None:
    """Consistent SQLite snapshot plus a tarball of data/ and sites/."""
    s = get_settings()
    out_dir = args.dir or s.backups_dir
    os.makedirs(out_dir, exist_ok=True)
    stamp = datetime.now().strftime("%Y%m%d-%H%M%S")
    db_copy = os.path.join(out_dir, f"platform-{stamp}.sqlite")
    src = sqlite3.connect(s.db_path)
    dst = sqlite3.connect(db_copy)
    with dst:
        src.backup(dst)
    src.close()
    dst.close()
    archive = os.path.join(out_dir, f"platform-{stamp}.tar.gz")
    with tarfile.open(archive, "w:gz") as tar:
        tar.add(db_copy, arcname="platform.sqlite")
        for sub in ("data", "sites"):
            if (s.root / sub).exists():
                tar.add(s.root / sub, arcname=sub)
    os.unlink(db_copy)
    print(archive)


def main() -> None:
    ap = argparse.ArgumentParser(prog="platform")
    sub = ap.add_subparsers(required=True)
    c = sub.add_parser("create-user")
    c.add_argument("username")
    c.add_argument("--admin", action="store_true")
    c.set_defaults(func=create_user)
    p = sub.add_parser("set-password")
    p.add_argument("username")
    p.set_defaults(func=set_password)
    t = sub.add_parser("create-token")
    t.add_argument("username")
    t.add_argument("name")
    t.add_argument("--days", type=int, default=90, help="0 = no expiry")
    t.set_defaults(func=create_api_token)
    b = sub.add_parser("backup")
    b.add_argument("dir", nargs="?")
    b.set_defaults(func=backup)
    args = ap.parse_args()

    get_settings().ensure_dirs()
    init_engine()
    run_migrations()
    args.func(args)


if __name__ == "__main__":
    main()
