"""Accounts, sessions and one-time tokens (no HTTP in here)."""
from __future__ import annotations

import hmac
import logging
from dataclasses import dataclass

from sqlalchemy import delete, func, select, update
from sqlalchemy.engine import Connection
from sqlalchemy.exc import IntegrityError

from . import config as C
from . import db as D
from .passwords import Busy, hash_password, verify_password
from .util import new_token, sha256_hex

log = logging.getLogger("foundation")


@dataclass
class User:
    id: int
    username: str
    role: str
    must_change: bool
    is_test: bool
    csrf_token: str
    session_id: int


class NameTaken(Exception):
    pass


class LimitReached(Exception):
    pass


class AuthService:
    def __init__(self, fd):
        self.fd = fd

    # users -----------------------------------------------------------------------------------
    def create_user(self, conn: Connection, username: str, pw_hash: str, role: str,
                    must_change: bool = False, is_test: bool = False) -> int:
        if (conn.execute(select(func.count()).select_from(D.users)).scalar() or 0) >= C.MAX_USERS:
            raise LimitReached("user limit reached")
        try:
            # callers abandon the whole transaction on NameTaken (a failed INSERT aborts it on PostgreSQL)
            r = conn.execute(D.users.insert().values(
                username=username, pw_hash=pw_hash, role=role, disabled=False, must_change=must_change,
                is_test=is_test, created_at=self.fd.now()))
        except IntegrityError as exc:
            raise NameTaken(username) from exc
        return int(r.inserted_primary_key[0])

    def get_by_name(self, conn: Connection, username: str):
        return conn.execute(select(D.users).where(D.users.c.username == username)).first()

    def kill_sessions(self, conn: Connection, user_id: int, keep_session_id: int | None = None) -> None:
        stmt = delete(D.sessions).where(D.sessions.c.user_id == user_id)
        if keep_session_id is not None:
            stmt = stmt.where(D.sessions.c.id != keep_session_id)
        conn.execute(stmt)

    def set_password(self, conn: Connection, user_id: int, pw_hash: str, must_change: bool) -> None:
        conn.execute(update(D.users).where(D.users.c.id == user_id).values(pw_hash=pw_hash, must_change=must_change))
        self.kill_sessions(conn, user_id)

    def admin_count(self, conn: Connection) -> int:
        return conn.execute(select(func.count()).select_from(D.users).where(
            D.users.c.role == "admin", D.users.c.disabled.is_(False), D.users.c.is_test.is_(False))).scalar() or 0

    def lock_enabled_admins(self, conn: Connection) -> list[int]:
        """Locking read (FOR UPDATE; SQLite serialises writers): must be the first statement of its transaction."""
        U = D.users
        stmt = select(U.c.id).where(U.c.role == "admin", U.c.disabled.is_(False), U.c.is_test.is_(False)).with_for_update()
        return [r[0] for r in conn.execute(stmt)]

    # sessions --------------------------------------------------------------------------------
    def start_session(self, conn: Connection, user_id: int, old_cookie: str | None = None) -> tuple[str, str]:
        """New session id every sign-in; the presented cookie's row (if any) is dropped (fixation)."""
        S = D.sessions
        if old_cookie:
            conn.execute(delete(S).where(S.c.token_hash == sha256_hex(old_cookie)))
        ids = [r[0] for r in conn.execute(select(S.c.id).where(S.c.user_id == user_id).order_by(S.c.id.desc()))]
        if len(ids) >= C.MAX_SESSIONS_PER_USER:
            conn.execute(delete(S).where(S.c.id.in_(ids[C.MAX_SESSIONS_PER_USER - 1:])))
        raw, csrf = new_token(), new_token()
        now = self.fd.now()
        conn.execute(S.insert().values(token_hash=sha256_hex(raw), user_id=user_id, csrf=csrf, created_at=now, last_seen=now))
        conn.execute(update(D.users).where(D.users.c.id == user_id).values(last_login_at=now))
        return raw, csrf

    def end_session(self, raw: str) -> None:
        with self.fd.db.engine.begin() as conn:
            conn.execute(delete(D.sessions).where(D.sessions.c.token_hash == sha256_hex(raw)))

    def lookup(self, raw: str | None) -> User | None:
        if not raw or len(raw) > 128:
            return None
        S, U = D.sessions, D.users
        now = self.fd.now()
        with self.fd.db.engine.begin() as conn:
            row = conn.execute(
                select(S.c.id, S.c.csrf, S.c.created_at, S.c.last_seen, U.c.id.label("uid"), U.c.username, U.c.role,
                       U.c.must_change, U.c.disabled, U.c.is_test)
                .join_from(S, U, S.c.user_id == U.c.id).where(S.c.token_hash == sha256_hex(raw))).first()
            if row is None:
                return None
            if row.disabled or now - row.created_at > C.SESSION_ABS_S or now - row.last_seen > C.SESSION_IDLE_S:
                conn.execute(delete(S).where(S.c.id == row.id))
                return None
            if now - row.last_seen > C.SESSION_TOUCH_S:
                conn.execute(update(S).where(S.c.id == row.id).values(last_seen=now))
        return User(row.uid, row.username, row.role, bool(row.must_change), bool(row.is_test), row.csrf, row.id)

    def csrf_for_cookie(self, raw: str) -> str | None:
        u = self.lookup(raw)
        return u.csrf_token if u else None

    # one-time tokens -------------------------------------------------------------------------
    def issue_token(self, conn: Connection, kind: str, *, user_id: int | None, role: str | None, created_by: str,
                    ttl: int) -> str:
        raw = new_token()
        now = self.fd.now()
        if kind == "invite":
            open_n = conn.execute(select(func.count()).select_from(D.tokens).where(
                D.tokens.c.kind == "invite", D.tokens.c.used_at.is_(None), D.tokens.c.expires_at > now)).scalar() or 0
            if open_n >= C.MAX_OUTSTANDING_INVITES:
                raise LimitReached("too many open invites")
        else:  # a new reset link replaces earlier ones for that account
            conn.execute(update(D.tokens).where(D.tokens.c.kind == "reset", D.tokens.c.user_id == user_id,
                                                D.tokens.c.used_at.is_(None)).values(used_at=now))
        conn.execute(D.tokens.insert().values(kind=kind, token_hash=sha256_hex(raw), user_id=user_id, role=role,
                                              created_by=created_by[:64], created_at=now, expires_at=now + ttl))
        return raw

    def peek_token(self, kind: str, raw: str):
        """Read-only check used by GET: a link scanner never consumes anything."""
        if not raw or len(raw) > 128:
            return None
        with self.fd.db.engine.connect() as conn:
            row = conn.execute(select(D.tokens).where(D.tokens.c.token_hash == sha256_hex(raw),
                                                      D.tokens.c.kind == kind)).first()
        if row is None or row.used_at is not None or row.expires_at <= self.fd.now():
            return None
        return row

    def consume_token(self, conn: Connection, kind: str, raw: str):
        """Atomic single use; call inside the transaction that does the work so a failure un-consumes it."""
        T = D.tokens
        row = conn.execute(select(T).where(T.c.token_hash == sha256_hex(raw or ""), T.c.kind == kind)).first()
        if row is None or row.used_at is not None or row.expires_at <= self.fd.now():
            return None
        r = conn.execute(update(T).where(T.c.id == row.id, T.c.used_at.is_(None)).values(used_at=self.fd.now()))
        return row if r.rowcount == 1 else None

    # step-up ---------------------------------------------------------------------------------
    def stepup_ok(self, user: User, password: str, addr: str) -> bool:
        key = sha256_hex(user.username)[:32]
        th = self.fd.throttle
        ab = th.reserve("addr", addr, C.ADDRESS_FAIL_LIMIT)  # attempts are counted before hashing
        if ab is None:
            return False
        kb = None if user.is_test else th.reserve("acct", key, C.ACCOUNT_FAIL_LIMIT)
        if not user.is_test and kb is None:
            th.unhit("addr", addr, ab)
            return False
        with self.fd.db.engine.connect() as conn:
            row = conn.execute(select(D.users.c.pw_hash).where(D.users.c.id == user.id)).first()
        try:
            ok = bool(row) and verify_password(password or "", row.pw_hash)
        except Busy:
            th.unhit("addr", addr, ab)
            th.unhit("acct", key, kb)
            raise
        if ok:
            th.unhit("addr", addr, ab)
            th.unhit("acct", key, kb)
        else:
            self.fd.audit.record("stepup_failed", actor=user.username, addr=addr)
        return ok

    # startup ---------------------------------------------------------------------------------
    def bootstrap(self) -> None:
        self._first_admin()
        self._test_account()

    def _first_admin(self) -> None:
        pw = self.fd.cfg.admin_password
        reset = self.fd.cfg.admin_reset and bool(pw)
        with self.fd.db.engine.begin() as conn:
            has_admin = bool(self.lock_enabled_admins(conn))  # locking read first
            marker = conn.execute(select(D.meta.c.name).where(D.meta.c.name == "first_admin")).first()
        if reset:
            return self._admin_reset(pw)
        if marker or has_admin:
            return  # ran once already (a retired admin is not resurrected), or an owner admin exists
        if not pw:
            log.warning("foundation: no admin password in the environment; no admin account was created")
            return
        self._check_admin_pw(pw)
        h = hash_password(pw)
        try:
            with self.fd.db.engine.begin() as conn:
                if self.get_by_name(conn, "admin") is None:
                    self.create_user(conn, "admin", h, "admin", must_change=True)
                else:  # a disabled or demoted account of that name: restore it, once
                    conn.execute(update(D.users).where(D.users.c.username == "admin").values(
                        pw_hash=h, role="admin", disabled=False, must_change=True, is_test=False))
                conn.execute(D.meta.insert().values(name="first_admin", value="admin", set_at=self.fd.now()))
        except (NameTaken, IntegrityError):
            return  # another replica did it first
        self.fd.audit.record("first_admin_created", actor="system", target="admin")

    def _check_admin_pw(self, pw: str) -> None:
        if len(pw) < C.ADMIN_PASSWORD_MIN:
            raise C.FoundationConfigError(f"the first admin password must be at least {C.ADMIN_PASSWORD_MIN} characters")

    def _admin_reset(self, pw: str) -> None:
        """Recovery: FOUNDATION_ADMIN_RESET=1 plus a new password env recreates/resets `admin` once per password."""
        self._check_admin_pw(pw)
        stamp = sha256_hex("reset:" + pw)[:32]
        with self.fd.db.engine.begin() as conn:
            done = conn.execute(select(D.meta.c.value).where(D.meta.c.name == "admin_reset")).scalar()
            if done == stamp:
                return
        h = hash_password(pw)
        with self.fd.db.engine.begin() as conn:
            row = self.get_by_name(conn, "admin")
            if row is None:
                self.create_user(conn, "admin", h, "admin", must_change=True)
            else:
                conn.execute(update(D.users).where(D.users.c.id == row.id).values(
                    pw_hash=h, role="admin", disabled=False, must_change=True, is_test=False))
                self.kill_sessions(conn, row.id)
            conn.execute(delete(D.meta).where(D.meta.c.name.in_(["admin_reset", "first_admin"])))
            conn.execute(D.meta.insert().values(name="admin_reset", value=stamp, set_at=self.fd.now()))
            conn.execute(D.meta.insert().values(name="first_admin", value="admin", set_at=self.fd.now()))
        self.fd.audit.record("admin_reset", actor="system", target="admin")

    def _test_account(self) -> None:
        pw = self.fd.cfg.test_password
        U = D.users
        with self.fd.db.engine.begin() as conn:
            row = self.get_by_name(conn, C.TEST_ACCOUNT_NAME)
            if pw and len(pw) < C.ADMIN_PASSWORD_MIN:
                raise C.FoundationConfigError("the platform test password is too short")
            if not pw:
                if row is not None and not row.disabled:  # exported or web-used: the account is switched off
                    # the hash is overwritten, so a later portal "enable" can't bring the known password back
                    conn.execute(update(U).where(U.c.id == row.id).values(disabled=True, pw_hash="!disabled"))
                    self.kill_sessions(conn, row.id)
                return
            if row is None:
                self.create_user(conn, C.TEST_ACCOUNT_NAME, hash_password(pw), "admin", is_test=True)
            elif row.disabled or not verify_password(pw, row.pw_hash):
                conn.execute(update(U).where(U.c.id == row.id).values(
                    disabled=False, pw_hash=hash_password(pw), must_change=False))
                self.kill_sessions(conn, row.id)


def equal(a: str, b: str) -> bool:
    return hmac.compare_digest(a.encode(), b.encode())
