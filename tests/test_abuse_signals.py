"""Abuse signals (app/abuse_signals.py): image denylist (and its false positives), kubelet counter deltas with resets,
proxy/throughput rules, CPU pinned vs bursty, merge/acknowledge through the shared upsert, and the leader job."""
import json
from datetime import timedelta

import pytest

from app import abuse_signals, config, models, scheduler, security_alerts
from app.providers.fake import FakeKubeProvider
from tests.conftest import utcnow_naive

NOW = utcnow_naive()
GIB = 1024 ** 3


def make_app(db, image="ghcr.io/example/site:1", **kw):
    a = models.App(owner_id=1, name=f"a{image[-6:]}{id(kw)}", hostname=f"h{db.query(models.App).count()}", image=image,
                   port=8080, status=kw.pop("status", "running"), **kw)
    db.add(a)
    db.commit()
    return a


def alerts(db, kind):
    return db.query(models.SecurityAlert).filter(models.SecurityAlert.kind == kind).all()


# image denylist
@pytest.mark.parametrize("image,tool", [
    ("teddysun/xray:latest", "xray"), ("v2fly/v2fly-core", "v2fly"), ("ghcr.io/x/sing-box:1", "sing-box"),
    ("shadowsocks/shadowsocks-libev", "shadowsocks"), ("ghcr.io/shadowsocks/ssserver-rust:1", "shadowsocks"),
    ("gogost/gost:3", "gost"), ("tor", "tor"), ("docker.io/library/tor:1", "tor"), ("x/tor-relay:1", "tor-relay"),
    ("x/tor-exit", "tor-exit"), ("linuxserver/wireguard", "wireguard"), ("weejewel/wg-easy", "wg-easy"),
    ("kylemanna/openvpn", "openvpn"), ("sameersbn/squid:3", "squid"), ("x/3proxy", "3proxy"),
    ("ajoergensen/tinyproxy", "tinyproxy"), ("tobyxdd/hysteria", "hysteria"), ("localhost:5000/brook", "brook"),
    ("x/ss-server", "ss-server"), ("x/trojan-go", "trojan-go"),
])
def test_denylist_matches(image, tool):
    assert abuse_signals.denylisted_tool(image) == tool


@pytest.mark.parametrize("image", [
    "ghcr.io/x/monitor:1", "x/editor", "x/vector:0.4", "timberio/vector", "x/vectorize", "x/factor", "x/story-tor-ial",
    "tor.example.com/x/blog", "x/ghost:5", "x/octopus", "x/brooklyn", "x/gostwriter", "x/xrayview", "ghcr.io/x/doctor:2",
    "x/wireguardian", "x/storyteller", "x/squidward",
])
def test_denylist_false_positives(image):
    assert abuse_signals.denylisted_tool(image) is None


def test_image_denylist_alert_medium_app_subject_and_merge(db_session):
    a = make_app(db_session, "teddysun/xray:1")
    make_app(db_session, "ghcr.io/x/monitor:1")
    security_alerts.run(db_session, NOW)
    [al] = alerts(db_session, "image_denylist")
    assert (al.severity, al.subject_type, al.subject_id, al.evidence) == ("medium", "app", str(a.id), {"match": "xray"})
    security_alerts.run(db_session, NOW + timedelta(minutes=5))
    assert alerts(db_session, "image_denylist")[0].count == 1  # same evidence: no inflation
    db_session.refresh(a)
    assert a.status == "running" and a.suspended_at is None  # alert only


def test_image_denylist_skips_deleted_app(db_session):
    a = make_app(db_session, "x/openvpn")
    a.deleted_at = NOW
    db_session.commit()
    security_alerts.run(db_session, NOW)
    assert alerts(db_session, "image_denylist") == []


def test_image_denylist_acknowledged_stays_quiet(db_session):
    make_app(db_session, "x/openvpn")
    security_alerts.run(db_session, NOW)
    admin = models.User(email="adm@example.com", password_hash="x", role="platform_admin")
    db_session.add(admin)
    db_session.commit()
    security_alerts.acknowledge(db_session, alerts(db_session, "image_denylist")[0], admin)
    security_alerts.run(db_session, NOW + timedelta(minutes=5))
    assert len(alerts(db_session, "image_denylist")) == 1


# traffic
def add_traffic(db, app_id, rows, start=None, step=timedelta(minutes=5)):
    start = start or NOW - timedelta(hours=1)
    for i, (rx, tx) in enumerate(rows):
        db.add(models.AppTrafficSample(app_id=app_id, ts=start + step * i, rx_bytes=rx, tx_bytes=tx))
    db.commit()


def test_window_deltas_drops_counter_reset():
    t = NOW
    samples = [(t, 100, 1000), (t + timedelta(minutes=5), 150, 3000), (t + timedelta(minutes=10), 10, 20),
               (t + timedelta(minutes=15), 30, 520)]
    rx, tx, last = abuse_signals.window_deltas(samples)
    assert (rx, tx) == (50 + 20, 2000 + 500)  # the reset interval (negative delta) is dropped
    assert last == t + timedelta(minutes=15)


def test_proxy_traffic_ratio_fires_medium(db_session):
    a = make_app(db_session)
    add_traffic(db_session, a.id, [(0, 0), (100 * 2 ** 20, 3 * GIB)])
    security_alerts.run(db_session, NOW)
    [al] = alerts(db_session, "proxy_traffic")
    assert (al.severity, al.subject_type, al.subject_id) == ("medium", "app", str(a.id))
    assert al.evidence["tx_mib"] == 3 * 1024 and "ip" not in str(al.evidence)
    assert alerts(db_session, "high_throughput") == []


def test_proxy_traffic_needs_volume_and_ratio(db_session):
    small, balanced = make_app(db_session), make_app(db_session)
    add_traffic(db_session, small.id, [(0, 0), (0, int(1.5 * GIB))])  # ratio fine, volume too low
    add_traffic(db_session, balanced.id, [(0, 0), (3 * GIB, 3 * GIB)])  # volume fine, ratio 1
    security_alerts.run(db_session, NOW)
    assert alerts(db_session, "proxy_traffic") == []


def test_proxy_traffic_counter_reset_is_not_a_spike(db_session):
    a = make_app(db_session)
    add_traffic(db_session, a.id, [(0, 5 * GIB), (0, 5 * GIB + 1000), (0, 100), (0, 2000)])  # pod restarted
    security_alerts.run(db_session, NOW)
    assert alerts(db_session, "proxy_traffic") == []


def test_high_throughput_low_severity(db_session):
    a = make_app(db_session)
    add_traffic(db_session, a.id, [(0, 0), (6 * GIB, 5 * GIB)])
    security_alerts.run(db_session, NOW)
    [al] = alerts(db_session, "high_throughput")
    assert al.severity == "low"
    assert alerts(db_session, "proxy_traffic") == []


def test_traffic_outside_window_ignored(db_session):
    a = make_app(db_session)
    add_traffic(db_session, a.id, [(0, 0), (0, 9 * GIB)], start=NOW - timedelta(hours=config.ABUSE_PROXY_WINDOW_H + 2))
    security_alerts.run(db_session, NOW)
    assert alerts(db_session, "proxy_traffic") == []


def test_traffic_alert_merges_on_new_samples(db_session):
    a = make_app(db_session)
    add_traffic(db_session, a.id, [(0, 0), (0, 3 * GIB)])
    security_alerts.run(db_session, NOW)
    add_traffic(db_session, a.id, [(0, 4 * GIB)], start=NOW - timedelta(minutes=2))
    security_alerts.run(db_session, NOW)
    [al] = alerts(db_session, "proxy_traffic")
    assert al.count == 2


def test_sample_traffic_stores_live_apps_only_and_prunes(db_session):
    live, asleep = make_app(db_session), make_app(db_session, status="sleeping")
    kube = FakeKubeProvider()
    kube.network_totals = {f"app-{live.id}": (5, 7), f"app-{asleep.id}": (1, 1), "app-9999": (1, 1), "app-x": (1, 1)}
    old = models.AppTrafficSample(app_id=live.id, ts=NOW - timedelta(hours=config.ABUSE_TRAFFIC_RETENTION_H + 1),
                                  rx_bytes=1, tx_bytes=1)
    db_session.add(old)
    db_session.commit()
    assert abuse_signals.sample_traffic(db_session, kube, NOW) == 1
    [row] = db_session.query(models.AppTrafficSample).all()
    assert (row.app_id, row.rx_bytes, row.tx_bytes) == (live.id, 5, 7)
    assert kube.network_calls == 1


def test_sample_traffic_read_failure_stores_nothing(db_session):
    make_app(db_session)
    kube = FakeKubeProvider()
    kube.network_error = RuntimeError("node down")
    with pytest.raises(RuntimeError):
        abuse_signals.sample_traffic(db_session, kube, NOW)
    assert db_session.query(models.AppTrafficSample).count() == 0


def test_job_samples_only_when_enabled(db_session, monkeypatch):
    a = make_app(db_session)
    kube = FakeKubeProvider()
    kube.network_totals = {f"app-{a.id}": (1, 2)}
    monkeypatch.setattr(scheduler, "SessionLocal", lambda: db_session)
    monkeypatch.setattr(db_session, "close", lambda: None)
    monkeypatch.setattr(scheduler, "try_acquire_leader", lambda: True)
    import app.dependencies as deps
    monkeypatch.setattr(deps, "get_kube", lambda: kube)
    scheduler.security_alerts_job()
    assert kube.network_calls == 0  # default off
    monkeypatch.setattr(config, "ABUSE_TRAFFIC_ENABLED", True)
    scheduler.security_alerts_job()
    assert kube.network_calls == 1 and db_session.query(models.AppTrafficSample).count() == 1


def test_traffic_default_off():
    assert config.ABUSE_TRAFFIC_ENABLED is False


# CPU pinned
def add_cpu(db, app_id, per_sample, *, hours=None, pods=1, skip=(), per_pod=None):
    hours = hours or config.ABUSE_CPU_PINNED_HOURS
    n = int(hours * 3600 / config.METRICS_SAMPLE_SECONDS)
    for i in range(n):
        if i in skip:
            continue
        ts = NOW - timedelta(seconds=(n - 1 - i) * config.METRICS_SAMPLE_SECONDS)
        db.add(models.AppMetricSample(app_id=app_id, ts=ts, cpu_m=per_sample(i), mem_mi=50, pods=pods,
                                per_pod=json.dumps(per_pod(i)) if per_pod else None))
    db.commit()


def test_retention_covers_the_pinned_window():
    assert config.METRICS_RETENTION_POINTS * config.METRICS_SAMPLE_SECONDS >= config.ABUSE_CPU_PINNED_HOURS * 3600


def test_cpu_pinned_fires(db_session):
    a = make_app(db_session)
    limit = config.DEFAULT_CPU_LIMIT_M
    add_cpu(db_session, a.id, lambda i: limit, skip={10, 11})  # two missing samples tolerated
    security_alerts.run(db_session, NOW)
    [al] = alerts(db_session, "cpu_pinned")
    assert (al.severity, al.subject_type, al.subject_id) == ("medium", "app", str(a.id))
    assert al.evidence["cpu_limit_m"] == limit


def test_cpu_pinned_sums_limit_over_pods(db_session):
    a = make_app(db_session)
    add_cpu(db_session, a.id, lambda i: config.DEFAULT_CPU_LIMIT_M * 2, pods=2)
    security_alerts.run(db_session, NOW)
    assert len(alerts(db_session, "cpu_pinned")) == 1
    b = make_app(db_session)
    add_cpu(db_session, b.id, lambda i: config.DEFAULT_CPU_LIMIT_M, pods=2)  # half of the summed limit
    security_alerts.run(db_session, NOW)
    assert [x.subject_id for x in alerts(db_session, "cpu_pinned")] == [str(a.id)]


def test_cpu_pinned_job_pod_beside_idle_web_pod_fires(db_session):
    limit = config.DEFAULT_CPU_LIMIT_M
    a = make_app(db_session)
    add_cpu(db_session, a.id, lambda i: limit + 5, pods=2,  # sum is ~50% of limit x pods: the old rule missed this
            per_pod=lambda i: {"web-1": [5, 40], "job-xyz": [limit, 60]})
    security_alerts.run(db_session, NOW)
    [al] = alerts(db_session, "cpu_pinned")
    assert al.subject_id == str(a.id)


def test_cpu_pinned_pod_may_change_between_samples(db_session):
    limit = config.DEFAULT_CPU_LIMIT_M
    a = make_app(db_session)
    add_cpu(db_session, a.id, lambda i: limit + 5, pods=2,  # a cron re-launches the miner under a new pod name
            per_pod=lambda i: {"web-1": [5, 40], f"cron-{i // 20}": [limit, 60]})
    security_alerts.run(db_session, NOW)
    assert len(alerts(db_session, "cpu_pinned")) == 1


def test_cpu_busy_pods_taking_turns_with_idle_gaps_do_not_fire(db_session):
    limit = config.DEFAULT_CPU_LIMIT_M
    a = make_app(db_session)
    add_cpu(db_session, a.id, lambda i: limit, pods=2,
            per_pod=lambda i: {"web-1": [5, 40], "job": [limit if i % 3 else 5, 60]})
    security_alerts.run(db_session, NOW)
    assert alerts(db_session, "cpu_pinned") == []


def test_cpu_per_pod_null_falls_back_to_the_sum(db_session):
    limit = config.DEFAULT_CPU_LIMIT_M
    a = make_app(db_session)
    add_cpu(db_session, a.id, lambda i: limit, pods=2)  # per_pod NULL: mean per pod is 50%, no alert
    security_alerts.run(db_session, NOW)
    assert alerts(db_session, "cpu_pinned") == []
    b = make_app(db_session)
    add_cpu(db_session, b.id, lambda i: 2 * limit, pods=2)
    security_alerts.run(db_session, NOW)
    assert [x.subject_id for x in alerts(db_session, "cpu_pinned")] == [str(b.id)]


def test_cpu_bursty_does_not_fire(db_session):
    a = make_app(db_session)
    limit = config.DEFAULT_CPU_LIMIT_M
    add_cpu(db_session, a.id, lambda i: limit if i % 3 else 5)  # a third of the time idle
    security_alerts.run(db_session, NOW)
    assert alerts(db_session, "cpu_pinned") == []


def test_cpu_pinned_needs_the_whole_window(db_session):
    a = make_app(db_session)
    add_cpu(db_session, a.id, lambda i: config.DEFAULT_CPU_LIMIT_M, hours=config.ABUSE_CPU_PINNED_HOURS - 1)
    security_alerts.run(db_session, NOW)
    assert alerts(db_session, "cpu_pinned") == []


def test_cpu_pinned_honours_owner_lowered_limit(db_session):
    a = make_app(db_session, owner_cpu_limit_m=100)
    add_cpu(db_session, a.id, lambda i: 95)
    security_alerts.run(db_session, NOW)
    [al] = alerts(db_session, "cpu_pinned")
    assert al.evidence["cpu_limit_m"] == 100


def test_cpu_rule_is_one_or_two_queries(db_session):
    from sqlalchemy import event
    for _ in range(5):
        a = make_app(db_session)
        add_cpu(db_session, a.id, lambda i: config.DEFAULT_CPU_LIMIT_M)
    stmts = []
    event.listen(db_session.get_bind(), "before_cursor_execute", lambda *args: stmts.append(args[2]))
    abuse_signals.rule_cpu_pinned(db_session, NOW)
    assert len(stmts) <= 4  # samples, apps, plus the cached settings reads; never per app


def _soft_delete(db, app_):
    app_.deleted_at = NOW
    db.commit()


def test_rules_skip_soft_deleted_apps(db_session):
    live, gone = make_app(db_session), make_app(db_session)
    add_cpu(db_session, live.id, lambda i: config.DEFAULT_CPU_LIMIT_M)
    add_cpu(db_session, gone.id, lambda i: config.DEFAULT_CPU_LIMIT_M)
    add_traffic(db_session, live.id, [(100 * 2 ** 20, 3 * GIB), (100 * 2 ** 20, 6 * GIB)])
    add_traffic(db_session, gone.id, [(100 * 2 ** 20, 3 * GIB), (100 * 2 ** 20, 6 * GIB)])
    _soft_delete(db_session, gone)
    for rule in (abuse_signals.rule_cpu_pinned, abuse_signals.rules_traffic, abuse_signals.rule_image_denylist):
        assert {f.subject_id for f in rule(db_session, NOW)} <= {str(live.id)}, rule.__name__
    assert {f.subject_id for f in abuse_signals.rule_cpu_pinned(db_session, NOW)} == {str(live.id)}
    assert {f.subject_id for f in abuse_signals.rules_traffic(db_session, NOW)} == {str(live.id)}


def test_run_purges_samples_of_soft_deleted_apps_only(db_session):
    live, gone = make_app(db_session), make_app(db_session)
    for a in (live, gone):
        add_cpu(db_session, a.id, lambda i: 10, hours=1)
        add_traffic(db_session, a.id, [(0, 0), (1, 1)])
    _soft_delete(db_session, gone)
    security_alerts.run(db_session, NOW)
    for model in (models.AppMetricSample, models.AppTrafficSample):
        ids = {r[0] for r in db_session.query(model.app_id).all()}
        assert ids == {live.id}, model
