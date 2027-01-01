"""Outbound notifications: per-app Slack, Discord and signed generic-webhook channels.

Flow: something happens (an AppEvent row, a deploy result, a suspension, a quota flip) -> `notify()` queues one
`notification_outbox` row per subscribed channel in the caller's transaction (deduped per channel+event inside
NOTIFY_THROTTLE_MINUTES) -> the scheduler job `deliver_due()` sends them with retries and backoff. Nothing is ever sent
inline in a request except the rate-limited "send test".

Security: the URL is a secret (Fernet at rest, only the host is shown); https only; Slack and Discord hosts are fixed;
generic webhooks must resolve to public addresses at save AND at send, and the real notifier pins the address it
validated (providers/notify.py). Payloads carry the app name, a fixed event title, a fixed platform message and a link:
never env values, logs or credentials.
"""
from __future__ import annotations

import hashlib
import hmac
import ipaddress
import json
import logging
import secrets
import time
from datetime import datetime, timedelta, timezone
from typing import Callable, Optional
from urllib.parse import urlsplit

from sqlalchemy import event, insert, select
from sqlalchemy.orm import Session

from app import config, crypto, models
from app.providers.base import Notifier, NotifyError

log = logging.getLogger(__name__)

KINDS = ("slack", "discord", "webhook")
EVENT_TITLES = {
    "deploy_succeeded": "Deploy succeeded",
    "deploy_failed": "Deploy failed",
    "rollback": "Automatic rollback",
    "crash": "App crashed or restarted",
    "oom": "App ran out of memory",
    "backup_failed": "Backup failed",
    "app_suspended": "App suspended",
    "quota_exceeded": "Storage or database quota reached",
    "moved_out": "App moved out of Kaisen",
}
EVENTS = tuple(EVENT_TITLES)
# AppEvent.kind -> notification event
_APP_EVENT_MAP = {"crashed": "crash", "disk": "crash", "evicted": "crash", "oom": "oom", "rollback": "rollback",
                  "backup_failed": "backup_failed"}

_SLACK_PATHS = ("/services/", "/workflows/", "/triggers/")
_DISCORD_HOSTS = ("discord.com", "discordapp.com")
_BLOCKED_SUFFIXES = (".local", ".internal", ".localhost", ".svc", ".cluster.local", ".lan", ".home.arpa")


def _now() -> datetime:
    return datetime.now(timezone.utc).replace(tzinfo=None)


# ------------------------------------------------------------------------------------------------ URL validation
_NON_PUBLIC_V6 = tuple(ipaddress.ip_network(n) for n in ("64:ff9b::/96", "64:ff9b:1::/48", "fec0::/10"))


def is_public_ip(ip) -> bool:
    """Global and not multicast; also refuses NAT64 (embeds an IPv4 address) and deprecated site-local ranges (K225)."""
    if isinstance(ip, ipaddress.IPv6Address):
        if ip.ipv4_mapped is not None:
            ip = ip.ipv4_mapped
        elif any(ip in n for n in _NON_PUBLIC_V6):
            return False
    return ip.is_global and not ip.is_multicast


def _is_public(ip_text: str) -> bool:
    try:
        ip = ipaddress.ip_address(ip_text.split("%")[0])
    except ValueError:
        return False
    return is_public_ip(ip)


def validate_url(kind: str, url: str, resolve: Optional[Callable[[str], list[str]]] = None) -> str:
    """Return the host if `url` is acceptable for `kind`, else raise ValueError with a user-safe reason.
    `resolve` (name -> IPs) is only used for generic webhooks."""
    if kind not in KINDS:
        raise ValueError("unknown channel type")
    if not url or len(url) > config.NOTIFY_URL_MAX_CHARS or any(c.isspace() or ord(c) < 32 for c in url):
        raise ValueError("That URL isn't valid.")
    try:
        parts = urlsplit(url)
        port = parts.port
    except ValueError:
        raise ValueError("That URL isn't valid.") from None
    host = (parts.hostname or "").lower().rstrip(".")
    if parts.scheme != "https" or not host:
        raise ValueError("The URL must start with https://")
    if parts.username is not None or parts.password is not None:
        raise ValueError("The URL can't contain a username or password.")
    if parts.fragment:
        raise ValueError("The URL can't contain a fragment.")
    if port not in (None, 443):
        raise ValueError("Only the default HTTPS port is allowed.")
    if kind == "slack":
        if host != "hooks.slack.com" or not parts.path.startswith(_SLACK_PATHS):
            raise ValueError("A Slack URL looks like https://hooks.slack.com/services/...")
        return host
    if kind == "discord":
        if host not in _DISCORD_HOSTS or not parts.path.startswith("/api/webhooks/"):
            raise ValueError("A Discord URL looks like https://discord.com/api/webhooks/...")
        return host
    # generic webhook: public destinations only
    if host == "localhost" or host.endswith(_BLOCKED_SUFFIXES) or "." not in host and ":" not in host:
        raise ValueError("That address isn't allowed: it must be a public host.")
    try:
        ipaddress.ip_address(host)
        literal = True
    except ValueError:
        literal = False
    if literal:
        if not _is_public(host):
            raise ValueError("That address isn't allowed: it must be a public host.")
        return host
    try:
        ips = (resolve or _default_resolve)(host)
    except Exception:  # noqa: BLE001
        raise ValueError("That address isn't allowed: it must be a public host.") from None
    if not ips or not all(_is_public(i) for i in ips):
        raise ValueError("That address isn't allowed: it must be a public host.")
    return host


def _default_resolve(host: str) -> list[str]:
    import socket
    return [i[4][0] for i in socket.getaddrinfo(host, 443, type=socket.SOCK_STREAM)]


# ------------------------------------------------------------------------------------------------ channels
def new_signing_secret() -> str:
    return "whsec_" + secrets.token_urlsafe(24)


def sign(secret: str, timestamp: str, body: bytes) -> str:
    """HMAC-SHA256 hex over b"<timestamp>." + body. Receivers recompute it and compare in constant time."""
    mac = hmac.new(secret.encode(), timestamp.encode() + b"." + body, hashlib.sha256)
    return "sha256=" + mac.hexdigest()


def masked_url(ch: models.NotificationChannel) -> str:
    return f"https://{ch.url_host}/..."


# ------------------------------------------------------------------------------------------------ enqueue
def _link(app_id: int) -> str:
    return f"{config.platform_public_url()}/apps/{app_id}"


def _enqueue(conn, app_id: int, ev: str, message: str, now: Optional[datetime] = None, *,
             channel_id: Optional[int] = None, dedupe: bool = True) -> int:
    """Queue one row per subscribed, enabled channel of `app_id`. Returns rows queued."""
    now = now or _now()
    ch = models.NotificationChannel.__table__
    ob = models.NotificationOutbox.__table__
    q = select(ch.c.id).where(ch.c.app_id == app_id)
    if channel_id is not None:
        q = q.where(ch.c.id == channel_id)
    else:
        q = q.where(ch.c.enabled.is_(True))
    n = 0
    for (cid,) in conn.execute(q).all():
        if channel_id is None:
            subs = conn.execute(select(ch.c.events).where(ch.c.id == cid)).scalar()
            if ev not in (subs or []):
                continue
        if dedupe:
            since = now - timedelta(minutes=config.NOTIFY_THROTTLE_MINUTES)
            hit = conn.execute(select(ob.c.id).where(ob.c.channel_id == cid, ob.c.event == ev,
                                                     ob.c.created_at >= since).limit(1)).first()
            if hit:
                continue
        conn.execute(insert(ob).values(channel_id=cid, app_id=app_id, event=ev,
                                       message=message[:config.NOTIFY_MESSAGE_CHARS], status="pending", attempts=0,
                                       next_attempt_at=now, created_at=now))
        n += 1
    return n


def notify(session: Session, app_id: int, ev: str, message: str) -> int:
    """Queue `ev` for the app's subscribed channels in the caller's transaction (the caller commits). Never raises:
    a notification problem must not break a deploy, a sweep or a suspension."""
    if ev not in EVENT_TITLES:
        return 0
    try:
        return _enqueue(session.connection(), app_id, ev, message)
    except Exception:  # noqa: BLE001
        log.exception("could not queue notification %s for app %s", ev, app_id)
        return 0


@event.listens_for(models.AppEvent, "after_insert")
def _on_app_event(mapper, connection, target) -> None:  # noqa: ARG001
    ev = _APP_EVENT_MAP.get(target.kind)
    if ev is None:
        return
    try:
        _enqueue(connection, target.app_id, ev, target.message)
    except Exception:  # noqa: BLE001
        log.exception("could not queue notification for app event %s", target.id)


# ------------------------------------------------------------------------------------------------ payloads
def _esc(text: str) -> str:
    return text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


def build_body(kind: str, app_id: int, app_name: str, ev: str, message: str, at: datetime) -> bytes:
    title = EVENT_TITLES.get(ev, "PicoPaaS test message" if ev == "test" else ev)
    link = _link(app_id)
    if kind == "slack":
        doc = {"text": f"*{_esc(title)}*: {_esc(app_name)}\n{_esc(message)}\n<{link}|Open in PicoPaaS>"}
    elif kind == "discord":
        doc = {"content": f"**{title}**: {app_name}\n{message}\n{link}"[:1900], "allowed_mentions": {"parse": []}}
    else:
        doc = {"event": ev, "title": title, "message": message, "app": {"id": app_id, "name": app_name},
               "url": link, "at": at.replace(tzinfo=timezone.utc).isoformat()}
    return json.dumps(doc, separators=(",", ":")).encode()


# ------------------------------------------------------------------------------------------------ delivery
def _backoff(attempts_done: int) -> timedelta:
    steps = config.NOTIFY_BACKOFF_SECONDS
    return timedelta(seconds=steps[min(attempts_done - 1, len(steps) - 1)])


def _attempt(session: Session, row: models.NotificationOutbox, ch: models.NotificationChannel, notifier: Notifier,
             resolve: Optional[Callable[[str], list[str]]], now: datetime) -> bool:
    """One delivery attempt: updates the outbox row and the channel's last_* fields. Commits."""
    row.attempts += 1
    err: Optional[str] = None
    permanent = False
    timed_out = False
    try:
        url = crypto.decrypt(ch.url_encrypted)
        validate_url(ch.kind, url, resolve)  # again at send time: the name may now point somewhere private
        app = session.get(models.App, row.app_id)
        body = build_body(ch.kind, row.app_id, app.name if app else f"app {row.app_id}", row.event, row.message, now)
        headers = {"Content-Type": "application/json", "User-Agent": "PicoPaaS-Notifier/1"}
        if ch.kind == "webhook" and ch.secret_encrypted:
            ts = str(int(now.replace(tzinfo=timezone.utc).timestamp()))
            headers[config.NOTIFY_TIMESTAMP_HEADER] = ts
            headers[config.NOTIFY_SIGNATURE_HEADER] = sign(crypto.decrypt(ch.secret_encrypted), ts, body)
        status = notifier.post(url, body, headers)
        if 200 <= status < 300:
            row.status = "sent"
            ch.last_status, ch.last_error, ch.last_success_at = "sent", None, now
        else:
            err = f"HTTP {status}"
            permanent = status not in (408, 429) and status < 500  # 3xx (no redirects), 4xx: retrying won't help
    except ValueError as exc:
        err, permanent = str(exc)[:200], True
    except NotifyError as exc:
        err, permanent = exc.message, not exc.retryable
        timed_out = exc.message == "timed out"
    if err is not None:
        row.last_error = err[:255]
        if permanent or row.attempts >= config.NOTIFY_MAX_ATTEMPTS:
            row.status = "failed"
            ch.last_status = "failed"
        else:
            row.next_attempt_at = now + _backoff(row.attempts)
            ch.last_status = "retrying"
        ch.last_error = err[:255]
    ch.last_attempt_at = now
    if timed_out:  # K230: park the channel's other pending rows so a blackhole endpoint is skipped on the next ticks
        later = now + timedelta(seconds=config.NOTIFY_TIMEOUT_PENALTY_SECONDS)
        ob = models.NotificationOutbox
        session.query(ob).filter(ob.channel_id == ch.id, ob.status == "pending", ob.next_attempt_at < later,
                                 ob.id != row.id).update({"next_attempt_at": later}, synchronize_session=False)
        if row.status == "pending" and row.next_attempt_at < later:
            row.next_attempt_at = later
    session.commit()
    return timed_out


def deliver_due(session: Session, notifier: Notifier, now: Optional[datetime] = None,
                resolve: Optional[Callable[[str], list[str]]] = None) -> int:
    """Send every due outbox row (oldest first, NOTIFY_BATCH at most). Returns attempts made."""
    now = now or _now()
    rows = session.execute(
        select(models.NotificationOutbox)
        .where(models.NotificationOutbox.status == "pending", models.NotificationOutbox.next_attempt_at <= now)
        .order_by(models.NotificationOutbox.id).limit(config.NOTIFY_BATCH)
    ).scalars().all()
    started = time.monotonic()
    slow: set[int] = set()  # channels that timed out this tick
    done = 0
    for row in rows:
        if time.monotonic() - started > config.NOTIFY_TICK_BUDGET_SECONDS:
            break  # K230: the rest stay pending for the next tick
        if row.channel_id in slow:
            continue
        done += 1
        ch = session.get(models.NotificationChannel, row.channel_id)
        if ch is None or not ch.enabled:
            row.status, row.last_error = "failed", "channel removed or disabled"
            session.commit()
            continue
        if _attempt(session, row, ch, notifier, resolve, now):
            slow.add(ch.id)
    return done


def purge_old(session: Session, now: Optional[datetime] = None) -> int:
    cutoff = (now or _now()) - timedelta(days=config.NOTIFY_OUTBOX_RETENTION_DAYS)
    ob = models.NotificationOutbox
    n = session.query(ob).filter(ob.status != "pending", ob.created_at < cutoff).delete(synchronize_session=False)
    session.commit()
    return n


def send_test(session: Session, ch: models.NotificationChannel, notifier: Notifier,
              resolve: Optional[Callable[[str], list[str]]] = None) -> models.NotificationOutbox:
    """Queue and immediately attempt one test message (no retries, no dedupe). The row records the outcome."""
    now = _now()
    row = models.NotificationOutbox(channel_id=ch.id, app_id=ch.app_id, event="test",
                                    message="This is a test message from PicoPaaS.", status="pending", attempts=0,
                                    next_attempt_at=now, created_at=now)
    session.add(row)
    session.flush()
    _attempt(session, row, ch, notifier, resolve, now)
    if row.status == "pending":  # a failed test is not retried in the background
        row.status = ch.last_status = "failed"
        session.commit()
    return row
