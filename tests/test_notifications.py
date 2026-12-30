"""Outbound notifications: channels (Slack, Discord, signed webhook), SSRF guard, outbox delivery, dedupe, retries."""
from __future__ import annotations

import json
from datetime import timedelta

import pytest

from app import config, crypto, models, notifications, projects, reconciler
from app.dependencies import get_notifier, get_notify_resolver
from app.main import app as fastapi_app
from app.providers.base import NotifyError
from app.providers.fake import FakeNotifier
from tests.conftest import register_and_login

SLACK = "https://hooks.slack.com/services/T000/B000/not-the-token"
DISCORD = "https://discord.com/api/webhooks/123/not-the-token"
HOOK = "https://hooks.example.com/pp/not-the-token"
PUBLIC = {"hooks.example.com": ["93.184.216.34"]}


@pytest.fixture()
def notifier():
    n = FakeNotifier()
    fastapi_app.dependency_overrides[get_notifier] = lambda: n
    fastapi_app.dependency_overrides[get_notify_resolver] = lambda: (lambda host: PUBLIC[host])
    yield n
    fastapi_app.dependency_overrides.pop(get_notifier, None)
    fastapi_app.dependency_overrides.pop(get_notify_resolver, None)


@pytest.fixture()
def world(make_client, notifier):
    owner, other = make_client(), make_client()
    register_and_login(owner, "owner@example.com")
    register_and_login(other, "other@example.com")
    app_id = owner.post("/apps", json={"name": "demo", "image": "example/demo:1", "port": 8080}).json()["id"]
    return {"owner": owner, "other": other, "app_id": app_id, "base": f"/apps/{app_id}/notifications"}


def _add(w, kind="slack", url=SLACK, events=("crash",), **extra):
    return w["owner"].post(w["base"], json={"kind": kind, "name": "ops", "url": url, "events": list(events), **extra})


def _crash(db, app_id, key="k1", kind="crashed"):
    from datetime import datetime, timezone
    db.add(models.AppEvent(app_id=app_id, at=datetime.now(timezone.utc).replace(tzinfo=None), kind=kind, message="Restarted: exit 1", dedupe_key=key))
    db.commit()


# ------------------------------------------------------------------------------------------------ create / mask
def test_create_masks_url_and_encrypts_at_rest(world, db_session):
    r = _add(world)
    assert r.status_code == 201, r.text
    body = r.json()
    assert body["url_masked"] == "https://hooks.slack.com/..."
    assert "not-the-token" not in r.text and body["signing_secret"] is None
    row = db_session.get(models.NotificationChannel, body["id"])
    assert "not-the-token" not in row.url_encrypted and crypto.decrypt(row.url_encrypted) == SLACK
    listing = world["owner"].get(world["base"])
    assert listing.status_code == 200 and "not-the-token" not in listing.text
    assert listing.json()["max_channels"] == config.NOTIFY_MAX_CHANNELS_PER_APP
    assert "crash" in listing.json()["events"]
    assert db_session.query(models.AuditLog).filter_by(action="notification.create").count() == 1


def test_webhook_secret_shown_once_and_encrypted(world, db_session):
    r = _add(world, "webhook", HOOK)
    secret = r.json()["signing_secret"]
    assert secret.startswith("whsec_")
    row = db_session.get(models.NotificationChannel, r.json()["id"])
    assert secret not in row.secret_encrypted and crypto.decrypt(row.secret_encrypted) == secret
    assert secret not in world["owner"].get(world["base"]).text


def test_discord_create(world):
    assert _add(world, "discord", DISCORD).status_code == 201


def test_cap_per_app(world):
    for _ in range(config.NOTIFY_MAX_CHANNELS_PER_APP):
        assert _add(world).status_code == 201
    assert _add(world).status_code == 409


# ------------------------------------------------------------------------------------------------ validation
@pytest.mark.parametrize("kind,url", [
    ("slack", "http://hooks.slack.com/services/a"),
    ("slack", "https://hooks.slack.com.evil.example/services/a"),
    ("slack", "https://hooks.slack.com@evil.example/services/a"),
    ("slack", "https://hooks.slack.com/other/a"),
    ("slack", "https://hooks.slack.com:8443/services/a"),
    ("discord", "https://discord.com/other"),
    ("discord", "https://evil.example/api/webhooks/1/a"),
    ("webhook", "http://hooks.example.com/x"),
    ("webhook", "https://127.0.0.1/x"),
    ("webhook", "https://10.0.0.5/x"),
    ("webhook", "https://169.254.169.254/latest/meta-data"),
    ("webhook", "https://[::1]/x"),
    ("webhook", "https://[::ffff:127.0.0.1]/x"),
    ("webhook", "https://100.64.0.1/x"),
    ("webhook", "https://localhost/x"),
    ("webhook", "https://kubernetes.default.svc/x"),
    ("webhook", "https://db.internal/x"),
    ("webhook", "https://user:pw@hooks.example.com/x"),
    ("webhook", "https://hooks.example.com:8080/x"),
    ("webhook", "ftp://hooks.example.com/x"),
])
def test_url_refused(world, kind, url):
    r = _add(world, kind, url)
    assert r.status_code == 422, (url, r.text)


def test_webhook_host_resolving_private_is_refused(world, notifier):
    PUBLIC["rebind.example.com"] = ["93.184.216.34", "10.1.2.3"]
    try:
        assert _add(world, "webhook", "https://rebind.example.com/x").status_code == 422
    finally:
        del PUBLIC["rebind.example.com"]


def test_unresolvable_webhook_host_is_refused(world):
    assert _add(world, "webhook", "https://nope.example.com/x").status_code == 422


def test_validation_errors(world):
    assert _add(world, events=[]).status_code == 422
    assert _add(world, events=["bogus"]).status_code == 422
    assert _add(world, kind="email").status_code == 422
    assert world["owner"].post(world["base"], json={"kind": "slack"}).status_code == 422


def test_send_time_recheck_refuses_rebinding(world, db_session):
    """The name passed at save time, then points at a private address: delivery refuses without posting."""
    ch = _add(world, "webhook", HOOK, events=["crash"]).json()
    _crash(db_session, world["app_id"])
    n = FakeNotifier()
    notifications.deliver_due(db_session, n, resolve=lambda host: ["10.0.0.9"])
    assert n.calls == []
    row = db_session.query(models.NotificationOutbox).one()
    assert row.status == "failed"
    assert db_session.get(models.NotificationChannel, ch["id"]).last_status == "failed"


def test_real_notifier_refuses_private_destination_and_redirects():
    from app.providers.notify import HttpNotifier

    real = HttpNotifier()
    assert real._client.follow_redirects is False
    with pytest.raises(NotifyError):
        real.post("https://localhost/x", b"{}", {})
    with pytest.raises(NotifyError):
        real.post("https://127.0.0.1/x", b"{}", {})
    with pytest.raises(NotifyError):
        real.post("http://hooks.example.com/x", b"{}", {})


# ------------------------------------------------------------------------------------------------ authz
def test_anonymous_gets_401(world, make_client):
    anon = make_client()
    base = world["base"]
    assert anon.get(base).status_code == 401
    assert anon.post(base, json={}).status_code == 401
    assert anon.delete(f"{base}/1").status_code == 401
    assert anon.post(f"{base}/1/test").status_code == 401


def test_other_tenant_gets_404_and_cannot_touch(world, db_session):
    cid = _add(world).json()["id"]
    o, base = world["other"], world["base"]
    assert o.get(base).status_code == 404
    assert o.post(base, json={"kind": "slack", "name": "x", "url": SLACK, "events": ["crash"]}).status_code == 404
    assert o.patch(f"{base}/{cid}", json={"enabled": False}).status_code == 404
    assert o.delete(f"{base}/{cid}").status_code == 404
    assert o.post(f"{base}/{cid}/test").status_code == 404
    assert db_session.get(models.NotificationChannel, cid) is not None


def test_channel_of_another_app_is_404(world, make_client):
    cid = _add(world).json()["id"]
    app2 = world["owner"].post("/apps", json={"name": "demo2", "image": "example/demo:1", "port": 8080}).json()["id"]
    assert world["owner"].delete(f"/apps/{app2}/notifications/{cid}").status_code == 404


def test_read_scope_key_cannot_write(world):
    key = world["owner"].post("/api/keys", json={"scope": "read"}).json()["key"]
    hdr = {"Authorization": f"Bearer {key}"}
    c = world["other"].__class__(fastapi_app)
    assert c.get(world["base"], headers=hdr).status_code == 200
    assert c.post(world["base"], headers=hdr, json={"kind": "slack", "name": "x", "url": SLACK,
                                                    "events": ["crash"]}).status_code == 403


def test_suspended_app_refuses_writes(world, db_session):
    cid = _add(world).json()["id"]
    app = db_session.get(models.App, world["app_id"])
    app.status = "suspended"
    db_session.commit()
    base = world["base"]
    assert _add(world).status_code == 409
    assert world["owner"].patch(f"{base}/{cid}", json={"enabled": False}).status_code == 409
    assert world["owner"].post(f"{base}/{cid}/test").status_code == 409


def test_update_and_delete_are_audited(world, db_session):
    cid = _add(world).json()["id"]
    r = world["owner"].patch(f"{world['base']}/{cid}", json={"events": ["oom", "crash"], "enabled": False,
                                                              "url": DISCORD.replace("discord", "discord")})
    assert r.status_code == 422  # a slack channel can't take a discord URL
    r = world["owner"].patch(f"{world['base']}/{cid}", json={"events": ["oom", "crash"], "enabled": False})
    assert r.status_code == 200 and r.json()["events"] == ["crash", "oom"] and r.json()["enabled"] is False
    assert world["owner"].delete(f"{world['base']}/{cid}").status_code == 204
    assert db_session.get(models.NotificationChannel, cid) is None
    actions = {a.action for a in db_session.query(models.AuditLog).all()}
    assert {"notification.create", "notification.update", "notification.delete"} <= actions
    assert all(SLACK not in (a.detail or "") for a in db_session.query(models.AuditLog).all())


# ------------------------------------------------------------------------------------------------ test send
def test_send_test_posts_and_is_rate_limited(world, notifier, db_session, monkeypatch):
    monkeypatch.setattr(config, "RATE_LIMIT_ENABLED", True)
    cid = _add(world, "webhook", HOOK).json()["id"]
    url = f"{world['base']}/{cid}/test"
    r = world["owner"].post(url)
    assert r.status_code == 200 and r.json() == {"status": "sent", "error": None}
    assert len(notifier.calls) == 1 and notifier.calls[0][0] == HOOK
    assert db_session.get(models.NotificationChannel, cid).last_status == "sent"
    for _ in range(config.NOTIFY_TEST_PER_HOUR - 1):
        assert world["owner"].post(url).status_code == 200
    assert world["owner"].post(url).status_code == 429


def test_send_test_reports_failure_without_retry(world, notifier, db_session):
    cid = _add(world).json()["id"]
    notifier.statuses = [500]
    r = world["owner"].post(f"{world['base']}/{cid}/test")
    assert r.json() == {"status": "failed", "error": "HTTP 500"}
    assert db_session.query(models.NotificationOutbox).one().status == "failed"
    assert db_session.get(models.NotificationChannel, cid).last_status == "failed"  # not "retrying": nothing tries it again


# ------------------------------------------------------------------------------------------------ delivery
def test_crash_event_queues_and_delivers_slack(world, notifier, db_session):
    _add(world, events=["crash"])
    _crash(db_session, world["app_id"])
    assert db_session.query(models.NotificationOutbox).count() == 1
    assert notifications.deliver_due(db_session, notifier) == 1
    url, body, headers = notifier.calls[0]
    assert url == SLACK and "demo" in json.loads(body)["text"]
    assert db_session.query(models.NotificationOutbox).one().status == "sent"
    ch = db_session.query(models.NotificationChannel).one()
    assert ch.last_status == "sent" and ch.last_success_at is not None


def test_unsubscribed_or_disabled_channel_gets_nothing(world, db_session):
    _add(world, events=["oom"])
    _add(world, events=["crash"], enabled=False)
    _crash(db_session, world["app_id"])
    assert db_session.query(models.NotificationOutbox).count() == 0


def test_dedupe_same_event_within_window(world, notifier, db_session):
    _add(world, events=["crash"])
    _crash(db_session, world["app_id"], "a")
    _crash(db_session, world["app_id"], "b")
    assert db_session.query(models.NotificationOutbox).count() == 1
    old = db_session.query(models.NotificationOutbox).one()
    old.created_at -= timedelta(minutes=config.NOTIFY_THROTTLE_MINUTES + 1)
    db_session.commit()
    _crash(db_session, world["app_id"], "c")
    assert db_session.query(models.NotificationOutbox).count() == 2


def test_event_kinds_map(world, db_session):
    _add(world, events=["oom", "rollback", "backup_failed"])
    for i, k in enumerate(["oom", "rollback", "backup_failed", "scaled"]):
        _crash(db_session, world["app_id"], f"k{i}", kind=k)
    got = sorted(r.event for r in db_session.query(models.NotificationOutbox).all())
    assert got == ["backup_failed", "oom", "rollback"]


def test_retry_with_backoff_then_give_up(world, notifier, db_session):
    _add(world, events=["crash"])
    _crash(db_session, world["app_id"])
    row = db_session.query(models.NotificationOutbox).one()
    t = row.next_attempt_at
    notifier.statuses = [500, NotifyError("timed out"), 503, 502]
    assert notifications.deliver_due(db_session, notifier, now=t) == 1
    db_session.refresh(row)
    assert row.status == "pending" and row.attempts == 1 and row.next_attempt_at > t
    assert db_session.query(models.NotificationChannel).one().last_status == "retrying"
    assert notifications.deliver_due(db_session, notifier, now=t) == 0  # not due yet
    for i in range(2, config.NOTIFY_MAX_ATTEMPTS + 1):
        t = row.next_attempt_at
        assert notifications.deliver_due(db_session, notifier, now=t) == 1
        db_session.refresh(row)
    assert row.status == "failed" and row.attempts == config.NOTIFY_MAX_ATTEMPTS
    assert db_session.query(models.NotificationChannel).one().last_status == "failed"
    assert len(notifier.calls) == config.NOTIFY_MAX_ATTEMPTS


def test_client_error_and_redirect_are_not_retried(world, notifier, db_session):
    _add(world, events=["crash", "oom"])
    _crash(db_session, world["app_id"], "a")
    _crash(db_session, world["app_id"], "b", kind="oom")
    notifier.statuses = [404, 302]
    notifications.deliver_due(db_session, notifier)
    rows = db_session.query(models.NotificationOutbox).order_by(models.NotificationOutbox.id).all()
    assert [r.status for r in rows] == ["failed", "failed"] and [r.attempts for r in rows] == [1, 1]


def test_webhook_payload_signature_and_no_secrets(world, notifier, db_session):
    created = _add(world, "webhook", HOOK, events=["crash"]).json()
    secret = created["signing_secret"]
    r = world["owner"].patch(f"/apps/{world['app_id']}", json={"env": [{"key": "API_TOKEN", "value": "not-the-env-value", "is_secret": True}]})
    assert r.status_code == 200, r.text
    _crash(db_session, world["app_id"])
    notifications.deliver_due(db_session, notifier, resolve=lambda host: PUBLIC[host])
    url, body, headers = notifier.calls[0]
    ts = headers[config.NOTIFY_TIMESTAMP_HEADER]
    assert headers[config.NOTIFY_SIGNATURE_HEADER] == notifications.sign(secret, ts, body)
    assert notifications.sign("not-the-secret", ts, body) != headers[config.NOTIFY_SIGNATURE_HEADER]
    doc = json.loads(body)
    assert doc["event"] == "crash" and doc["app"] == {"id": world["app_id"], "name": "demo"}
    text = body.decode()
    for forbidden in (secret, HOOK, "not-the-env-value", "not-the-token"):
        assert forbidden not in text
    assert set(doc) == {"event", "title", "message", "app", "url", "at"}


def test_discord_blocks_mentions_and_slack_escapes(world, notifier, db_session):
    _add(world, "discord", DISCORD, events=["crash"])
    _add(world, "slack", SLACK, events=["crash"])
    app = db_session.get(models.App, world["app_id"])
    app.name = "<!channel>"
    db_session.commit()
    _crash(db_session, world["app_id"])
    notifications.deliver_due(db_session, notifier)
    docs = {c[0]: json.loads(c[1]) for c in notifier.calls}
    assert docs[DISCORD]["allowed_mentions"] == {"parse": []}
    assert "<!channel>" not in docs[SLACK]["text"] and "&lt;!channel&gt;" in docs[SLACK]["text"]


def test_deploy_failed_suspended_and_quota_hooks(world, db_session):
    _add(world, events=["deploy_failed", "app_suspended", "quota_exceeded", "deploy_succeeded"])
    app = db_session.get(models.App, world["app_id"])
    reconciler._fail(db_session, app, "The app didn't start in time.")
    projects.suspend_app_row(app, "admin", None, "x")
    db_session.commit()
    got = sorted(r.event for r in db_session.query(models.NotificationOutbox).all())
    assert got == ["app_suspended", "deploy_failed"]


def test_deploy_succeeded_hook(world, db_session):
    from app import image_history

    _add(world, events=["deploy_succeeded"])
    app = db_session.get(models.App, world["app_id"])
    app.status, app.image_digest = "running", "sha256:" + "a" * 64
    assert image_history.record_running(db_session, app)
    assert [r.event for r in db_session.query(models.NotificationOutbox).all()] == ["deploy_succeeded"]


def test_deleting_channel_drops_queue(world, db_session):
    cid = _add(world).json()["id"]
    _crash(db_session, world["app_id"])
    world["owner"].delete(f"{world['base']}/{cid}")
    assert db_session.query(models.NotificationOutbox).count() == 0


def test_purge_old_keeps_pending(world, db_session):
    _add(world)
    _crash(db_session, world["app_id"])
    row = db_session.query(models.NotificationOutbox).one()
    row.created_at -= timedelta(days=config.NOTIFY_OUTBOX_RETENTION_DAYS + 1)
    db_session.commit()
    assert notifications.purge_old(db_session) == 0
    row.status = "sent"
    db_session.commit()
    assert notifications.purge_old(db_session) == 1


def test_scheduler_job_function_runs(world, notifier, db_session, monkeypatch):
    from app import scheduler

    _add(world)
    _crash(db_session, world["app_id"])
    monkeypatch.setattr(scheduler, "SessionLocal", lambda: db_session)
    monkeypatch.setattr(db_session, "close", lambda: None)
    monkeypatch.setattr("app.dependencies.get_notifier", lambda: notifier)
    scheduler.notifications_job()
    assert len(notifier.calls) == 1


def test_purge_runs_in_its_own_hourly_job_not_the_delivery_tick(world, db_session, monkeypatch):
    from app import notifications, scheduler

    calls = []
    monkeypatch.setattr(notifications, "purge_old", lambda session, *a, **k: calls.append(1) or 0)
    monkeypatch.setattr(scheduler, "SessionLocal", lambda: db_session)
    monkeypatch.setattr(db_session, "close", lambda: None)
    monkeypatch.setattr("app.dependencies.get_notifier", lambda: None)
    monkeypatch.setattr(notifications, "deliver_due", lambda *a, **k: 0)
    scheduler.notifications_job()
    assert calls == []
    scheduler.notifications_purge_job()
    assert calls == [1]


# ------------------------------------------------------------------------------------------------ wave 2026-12-21
def test_private_and_unresolvable_hosts_share_one_message(world):
    private = world["owner"].post(world["base"], json={"kind": "webhook", "name": "a", "url": "https://private-host.example.com/x", "events": ["crash"]})
    gone = world["owner"].post(world["base"], json={"kind": "webhook", "name": "b", "url": "https://nowhere-host.example.com/x", "events": ["crash"]})
    assert private.status_code == gone.status_code == 422
    assert private.json()["detail"] == gone.json()["detail"]


def test_a_timing_out_channel_is_parked_and_does_not_block_the_others(world, notifier, db_session):
    a = _add(world).json()["id"]
    b = _add(world, "discord", DISCORD).json()["id"]
    _crash(db_session, world["app_id"], "t1")
    _crash(db_session, world["app_id"], "t2", kind="oom")
    # first row (channel a) times out; channel a's other row must be skipped this tick, channel b's rows still go out
    notifier.statuses = [NotifyError("timed out")]
    now = notifications._now()
    sent = notifications.deliver_due(db_session, notifier, now=now)
    db_session.expire_all()
    rows = db_session.query(models.NotificationOutbox).order_by(models.NotificationOutbox.id).all()
    a_rows = [r for r in rows if r.channel_id == a]
    assert sent == len(notifier.calls)
    assert all(r.next_attempt_at >= now + timedelta(seconds=config.NOTIFY_TIMEOUT_PENALTY_SECONDS) for r in a_rows if r.status == "pending")
    assert any(r.channel_id == b and r.status == "sent" for r in rows)
    # next tick right away: channel a is still parked
    before = len(notifier.calls)
    notifications.deliver_due(db_session, notifier, now=now + timedelta(seconds=30))
    assert all(c[0] != SLACK for c in notifier.calls[before:])


def test_tick_budget_stops_new_deliveries(world, notifier, db_session, monkeypatch):
    _add(world)
    _crash(db_session, world["app_id"], "b1")
    monkeypatch.setattr(config, "NOTIFY_TICK_BUDGET_SECONDS", -1.0)
    assert notifications.deliver_due(db_session, notifier) == 0 and notifier.calls == []
    assert db_session.query(models.NotificationOutbox).filter_by(status="pending").count() == 1


@pytest.mark.parametrize("ip", ["64:ff9b::7f00:1", "64:ff9b:1::1", "fec0::1", "::1", "10.0.0.1"])
def test_is_public_ip_rejects_embedded_and_site_local_ranges(ip):
    import ipaddress
    assert notifications.is_public_ip(ipaddress.ip_address(ip)) is False
    assert notifications.is_public_ip(ipaddress.ip_address("93.184.216.34")) is True
