"""Outbound abuse alerts from Hubble flows (app/abuse_flows.py): fake FlowSource for the rules, the real wire codec and
the real grpclib transport against an in-process server for providers/hubble.py."""
import asyncio
import logging
import threading
import time
from datetime import timedelta

import pytest

from app import abuse_flows, config, models, scheduler
from app.providers import hubble
from app.providers.base import FlowRecord, FlowSourceError
from app.providers.fake import FakeFlowSource
from tests.conftest import utcnow_naive

NOW = utcnow_naive()


@pytest.fixture(autouse=True)
def _enabled(monkeypatch):
    monkeypatch.setattr(config, "ABUSE_FLOWS_ENABLED", True)


def conns(ns, n_dsts, port=443, per=1, at=None):
    at = at or NOW - timedelta(minutes=1)
    return [FlowRecord(ns, f"198.51.{i // 250}.{i % 250}", port, "forwarded", at) for i in range(n_dsts) for _ in range(per)]


def agg_of(flows):
    agg = abuse_flows.FlowAggregator()
    for f in flows:
        agg.add(f)
    return agg


def run(db, flows, now=NOW):
    return abuse_flows.run(db, now, agg_of(flows))


def alerts(db, kind=None):
    q = db.query(models.SecurityAlert)
    if kind:
        q = q.filter(models.SecurityAlert.kind == kind)
    return q.order_by(models.SecurityAlert.id).all()


def test_host_scan_high_and_no_ips_in_evidence(db_session):
    assert run(db_session, conns("app-7", config.ABUSE_SCAN_DISTINCT_DSTS)) == 1
    (a,) = alerts(db_session)
    assert (a.kind, a.severity, a.subject_type, a.subject_id) == ("outbound_host_scan", "high", "app", "7")
    assert a.evidence["distinct_destinations"] == config.ABUSE_SCAN_DISTINCT_DSTS
    assert a.evidence["app_id"] == 7 and a.evidence["top_ports"] == [443]
    assert a.evidence["new_connections"] == config.ABUSE_SCAN_DISTINCT_DSTS
    assert "198.51" not in str(a.evidence) + a.message


def test_just_under_host_scan_threshold_is_quiet(db_session):
    assert run(db_session, conns("app-7", config.ABUSE_SCAN_DISTINCT_DSTS - 1)) == 0
    assert alerts(db_session) == []


def test_port_scan_few_hosts(db_session):
    flows = [FlowRecord("app-8", "203.0.113.5", p, "forwarded", NOW - timedelta(minutes=1))
             for p in range(1, config.ABUSE_SCAN_DISTINCT_PORTS + 1)]
    run(db_session, flows)
    (a,) = alerts(db_session)
    assert (a.kind, a.severity, a.subject_id) == ("outbound_port_scan", "high", "8")
    assert a.evidence["distinct_ports"] == config.ABUSE_SCAN_DISTINCT_PORTS and len(a.evidence["top_ports"]) <= 3


def test_many_ports_on_many_hosts_is_not_a_port_scan(db_session):
    flows = [FlowRecord("app-8", f"203.0.113.{i}", 1000 + i, "forwarded", NOW - timedelta(minutes=1))
             for i in range(config.ABUSE_SCAN_PORT_MAX_HOSTS + 1)]
    flows += [FlowRecord("app-8", "203.0.113.1", 2000 + i, "forwarded", NOW - timedelta(minutes=1)) for i in range(120)]
    run(db_session, flows)
    assert alerts(db_session, "outbound_port_scan") == []


def test_brute_force_fanout_medium(db_session):
    run(db_session, conns("app-9", config.ABUSE_BRUTE_DISTINCT_DSTS, port=22))
    (a,) = alerts(db_session)
    assert (a.kind, a.severity) == ("outbound_brute_force", "medium")
    assert a.evidence["brute_ports"] == [22] and a.evidence["brute_max_destinations"] == config.ABUSE_BRUTE_DISTINCT_DSTS


def test_brute_port_fanout_under_threshold_and_on_443_is_quiet(db_session):
    run(db_session, conns("app-9", config.ABUSE_BRUTE_DISTINCT_DSTS - 1, port=22) + conns("app-9", 150, port=443))
    assert alerts(db_session) == []


def test_dropped_attempts_low(db_session):
    flows = [FlowRecord("app-3", "192.0.2.9", 25, "dropped", NOW - timedelta(minutes=2), new_connection=False)
             for _ in range(config.ABUSE_DROPPED_MIN)]
    run(db_session, flows)
    (a,) = alerts(db_session)
    assert (a.kind, a.severity, a.evidence["top_ports"]) == ("outbound_blocked_ports", "low", [25])
    assert a.evidence["dropped"] == config.ABUSE_DROPPED_MIN
    assert "192.0.2.9" not in str(a.evidence) + a.message


def test_normal_app_no_alert(db_session):
    flows = (conns("app-4", 8, port=443, per=40) + conns("app-4", 1, port=3306, per=200)
             + [FlowRecord("app-4", "192.0.2.1", 25, "dropped", NOW, new_connection=False)] * 3)
    assert run(db_session, flows) == 0
    assert alerts(db_session) == []


def test_non_tenant_namespace_ignored(db_session):
    run(db_session, conns("kube-system", 300) + conns("app-x", 300))
    assert alerts(db_session) == []


def test_disabled_does_nothing(db_session, monkeypatch):
    monkeypatch.setattr(config, "ABUSE_FLOWS_ENABLED", False)
    assert run(db_session, conns("app-7", 300)) == 0
    assert alerts(db_session) == []


def test_dedupe_merge_only_on_newer_evidence(db_session):
    agg = agg_of(conns("app-7", 250, at=NOW - timedelta(minutes=3)))
    assert abuse_flows.run(db_session, NOW, agg) == 1
    assert abuse_flows.run(db_session, NOW, agg) == 0  # same aggregate again: nothing new
    for f in conns("app-7", 250, at=NOW - timedelta(minutes=1)):
        agg.add(f)
    assert abuse_flows.run(db_session, NOW, agg) == 1
    (a,) = alerts(db_session)
    assert a.count == 2


def test_window_expiry_drops_old_flows(db_session):
    old = NOW - timedelta(minutes=config.ABUSE_FLOWS_WINDOW_MINUTES + 1)
    agg = agg_of(conns("app-7", 250, at=old))
    assert agg.namespaces() == 1
    assert abuse_flows.run(db_session, NOW, agg) == 0  # all outside the window at evaluation time
    assert agg.namespaces() == 0 and alerts(db_session) == []


def test_window_is_rolling_across_the_stream(db_session):
    """Half the hosts early in the window and half later still count together; one more minute and the early half is out."""
    half = config.ABUSE_SCAN_DISTINCT_DSTS // 2
    early = conns("app-7", half, at=NOW - timedelta(minutes=config.ABUSE_FLOWS_WINDOW_MINUTES - 1))
    late = [FlowRecord("app-7", f"203.0.113.{i}", 443, "forwarded", NOW - timedelta(minutes=1)) for i in range(half)]
    agg = agg_of(early + late)
    assert abuse_flows.run(db_session, NOW, agg) == 1
    assert abuse_flows.run(db_session, NOW + timedelta(minutes=3), agg_of(early + late)) == 0


def test_memory_is_bounded_under_a_flood():
    agg = abuse_flows.FlowAggregator()
    at = NOW
    for i in range(20000):  # one hostile namespace: distinct hosts, ports, brute-port hosts, dropped
        agg.add(FlowRecord("app-1", f"10.{i // 65000}.{i // 250 % 250}.{i % 250}", 1 + i % 60000, "forwarded", at))
        agg.add(FlowRecord("app-1", f"11.{i // 65000}.{i // 250 % 250}.{i % 250}", 22, "forwarded", at))
        agg.add(FlowRecord("app-1", "192.0.2.1", 25, "dropped", at, new_connection=False))
    ns = agg._ns["app-1"]
    assert len(ns.dsts) <= abuse_flows._cap(config.ABUSE_SCAN_DISTINCT_DSTS)
    assert len(ns.ports) <= abuse_flows._cap(config.ABUSE_SCAN_DISTINCT_PORTS)
    assert len(ns.brute[22]) <= abuse_flows._cap(config.ABUSE_BRUTE_DISTINCT_DSTS)
    assert len(ns.dropped) <= abuse_flows._cap(config.ABUSE_DROPPED_MIN)
    assert len(ns.conn_minutes) <= config.ABUSE_FLOWS_WINDOW_MINUTES + 2


def test_namespace_count_is_bounded(monkeypatch):
    monkeypatch.setattr(config, "ABUSE_FLOWS_MAX_NAMESPACES", 5)
    agg = agg_of([FlowRecord(f"app-{i}", "198.51.100.1", 443, "forwarded", NOW) for i in range(50)])
    assert agg.namespaces() == 5


def test_flood_still_alerts_after_hitting_caps(db_session):
    flows = conns("app-1", config.ABUSE_SCAN_DISTINCT_DSTS * 5)
    assert run(db_session, flows) == 1
    (a,) = alerts(db_session)
    assert a.evidence["distinct_destinations"] == abuse_flows._cap(config.ABUSE_SCAN_DISTINCT_DSTS)


def test_full_sets_do_not_prune_on_every_flow(monkeypatch):
    """A tenant flooding new destinations at the cap must not make each flow pay a full-set rebuild (CPU amplification)."""
    calls = []
    real = abuse_flows._NsAgg.prune
    monkeypatch.setattr(abuse_flows._NsAgg, "prune", lambda self, c: (calls.append(1), real(self, c))[1])
    cap = abuse_flows._cap(config.ABUSE_SCAN_DISTINCT_DSTS)
    agg_of(conns("app-1", cap * 10))  # all at the same flow time
    assert len(calls) <= 1


def test_unexpected_error_in_the_stream_reconnects_instead_of_killing_the_thread(fast, streamers, monkeypatch):
    src = FakeFlowSource(conns("app-7", 2))
    st = streamers(src)
    boom = {"n": 0}
    real = st.agg.add

    def flaky(f):
        boom["n"] += 1
        if boom["n"] == 1:
            raise RuntimeError("bug on hostile input")
        real(f)

    monkeypatch.setattr(st.agg, "add", flaky)
    st.start()
    assert wait_for(lambda: src.connects >= 2 and st.running)


def test_run_logs_one_status_line(db_session, caplog):
    agg = agg_of(conns("app-7", config.ABUSE_SCAN_DISTINCT_DSTS))
    with caplog.at_level(logging.INFO, logger="app.abuse_flows"):
        abuse_flows.run(db_session, NOW, agg, up=True)
    msgs = [r.getMessage() for r in caplog.records]
    assert f"abuse flows: stream up=True, {config.ABUSE_SCAN_DISTINCT_DSTS} flows seen since last run, 1 namespaces, 1 alerts" in msgs


def test_job_evaluates_without_any_relay_call(monkeypatch, db_session):
    monkeypatch.setattr(scheduler, "SessionLocal", lambda: db_session)
    monkeypatch.setattr(db_session, "close", lambda: None)
    monkeypatch.setattr(scheduler, "try_acquire_leader", lambda: True)
    monkeypatch.setattr(abuse_flows, "aggregator", agg_of(conns("app-7", config.ABUSE_SCAN_DISTINCT_DSTS)))
    called = []
    monkeypatch.setattr("app.dependencies.get_flow_source", lambda: called.append(1))
    scheduler.abuse_flows_job()
    assert called == [] and len(alerts(db_session)) == 1


def test_job_skips_on_non_leader(monkeypatch, db_session):
    monkeypatch.setattr(scheduler, "try_acquire_leader", lambda: False)
    monkeypatch.setattr(abuse_flows, "aggregator", agg_of(conns("app-7", config.ABUSE_SCAN_DISTINCT_DSTS)))
    scheduler.abuse_flows_job()
    assert alerts(db_session) == []


# --- the stream thread ------------------------------------------------------------------------------------------------
@pytest.fixture
def fast(monkeypatch):
    monkeypatch.setattr(config, "ABUSE_FLOWS_BACKOFF_MIN_S", 0.01)
    monkeypatch.setattr(config, "ABUSE_FLOWS_BACKOFF_MAX_S", 0.04)
    monkeypatch.setattr(config, "ABUSE_FLOWS_LEADER_RECHECK_S", 0.05)


def wait_for(cond, timeout=5.0):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if cond():
            return True
        time.sleep(0.01)
    return False


@pytest.fixture
def streamers():
    made = []

    def make(source, leader=lambda: True):
        st = abuse_flows.FlowStreamer(source, abuse_flows.FlowAggregator(), leader)
        made.append(st)
        return st

    yield make
    for st in made:
        st.stop()
    assert not [t for t in threading.enumerate() if t.name == "abuse-flow-stream"]


def test_stream_feeds_the_aggregate_and_evaluates(db_session, fast, streamers):
    src = FakeFlowSource(conns("app-7", config.ABUSE_SCAN_DISTINCT_DSTS))
    st = streamers(src)
    st.start()
    assert wait_for(lambda: st.agg.flows_seen == config.ABUSE_SCAN_DISTINCT_DSTS)
    assert st.up and st.status()["up"] and st.status()["last_flow_at"] is not None
    src.feed(*conns("app-7", 3, port=22))  # a live stream keeps delivering
    assert wait_for(lambda: st.agg.flows_seen == config.ABUSE_SCAN_DISTINCT_DSTS + 3)
    assert abuse_flows.run(db_session, NOW, st.agg, up=st.up) == 1
    assert alerts(db_session)[0].kind == "outbound_host_scan"
    st.stop()
    assert not st.running and not st.up


def test_stream_only_on_leader_and_follows_leadership(fast, streamers):
    flag = {"leader": False}
    src = FakeFlowSource(conns("app-7", 3))
    st = streamers(src, leader=lambda: flag["leader"])
    st.start()
    time.sleep(0.3)
    assert src.connects == 0 and not st.up and st.agg.flows_seen == 0  # not the leader: no stream at all
    flag["leader"] = True
    assert wait_for(lambda: st.up and st.agg.flows_seen == 3)
    flag["leader"] = False  # leadership lost: the stream is dropped
    assert wait_for(lambda: not st.up)
    connects = src.connects
    time.sleep(0.3)
    assert src.connects == connects


def test_reconnects_after_error_with_one_warning_and_one_recovery(fast, streamers, caplog):
    src = FakeFlowSource(conns("app-7", 2))
    src.errors = [FlowSourceError("hubble relay unavailable (OSError)")] * 3
    st = streamers(src)
    with caplog.at_level(logging.INFO, logger="app.abuse_flows"):
        st.start()
        assert wait_for(lambda: st.up and st.agg.flows_seen == 2)
    assert src.connects == 4
    warns = [r for r in caplog.records if r.levelno == logging.WARNING]
    assert len(warns) == 1
    assert len([r for r in caplog.records if "reachable again" in r.getMessage()]) == 1


def test_stream_that_ends_is_reconnected(fast, streamers):
    src = FakeFlowSource(conns("app-7", 1), hold=False)  # closes after its flows
    st = streamers(src)
    st.start()
    assert wait_for(lambda: src.connects >= 3)
    assert st.errors >= 2


def test_backoff_is_capped(fast, streamers, monkeypatch):
    sleeps = []
    real = abuse_flows.random.uniform
    monkeypatch.setattr(abuse_flows.random, "uniform", lambda a, b: (sleeps.append(1), real(a, b))[1])
    src = FakeFlowSource()
    src.errors = [FlowSourceError("x")] * 8
    st = streamers(src)
    st.start()
    assert wait_for(lambda: src.connects >= 9 and st.up)
    assert len(sleeps) >= 8


def test_status_without_a_stream_is_down():
    s = abuse_flows.status()
    assert s["running"] is False and s["up"] is False and set(s) >= {"enabled", "flows_seen", "last_flow_at", "namespaces"}


def test_start_and_stop_stream_are_idempotent_and_gated(monkeypatch, fast):
    src = FakeFlowSource(conns("app-7", 2))
    monkeypatch.setattr("app.dependencies.get_flow_source", lambda: src)
    monkeypatch.setattr(scheduler, "try_acquire_leader", lambda: True)
    monkeypatch.setattr(config, "ABUSE_FLOWS_ENABLED", False)
    assert abuse_flows.start_stream() is None  # disabled: no thread
    monkeypatch.setattr(config, "ABUSE_FLOWS_ENABLED", True)
    monkeypatch.setattr(abuse_flows, "aggregator", abuse_flows.FlowAggregator())
    try:
        st = abuse_flows.start_stream()
        assert abuse_flows.start_stream() is st
        assert wait_for(lambda: abuse_flows.status()["flows_seen"] == 2)
        assert abuse_flows.status()["up"] is True
    finally:
        abuse_flows.stop_stream()
    assert abuse_flows.streamer is None
    assert not [t for t in threading.enumerate() if t.name == "abuse-flow-stream"]


def test_no_thread_is_started_by_default():
    assert abuse_flows.streamer is None
    assert not [t for t in threading.enumerate() if t.name == "abuse-flow-stream"]


def test_the_flow_that_cleans_a_full_set_is_counted():
    agg = abuse_flows.FlowAggregator()
    full, later = 2 * config.ABUSE_SCAN_DISTINCT_DSTS, NOW + timedelta(minutes=config.ABUSE_FLOWS_WINDOW_MINUTES + 1)
    for i in range(full):
        agg.add(FlowRecord("app-7", f"10.0.{i // 250}.{i % 250}", 22, "forwarded", NOW))
    agg.add(FlowRecord("app-7", "new", 22, "forwarded", later))
    assert list(agg._ns["app-7"].dsts) == ["new"] and list(agg._ns["app-7"].brute[22]) == ["new"]


# --- codec and transport ---------------------------------------------------------------------------------------------
# Destination endpoints as seen live (2026-12-23): reserved world identity, or a per-CIDR identity labelled reserved:world.
WORLD_DST = hubble._vi(2, 2)
CIDR_WORLD_DST = hubble._vi(2, 16777231) + hubble._ld(4, b"cidr:203.0.113.0/24") + hubble._ld(4, b"reserved:world")
IN_CLUSTER_DST = hubble._vi(2, 8364) + hubble._ld(4, b"k8s:app.kubernetes.io/name=traefik")


def make_flow(ns="app-5", dst="198.51.100.7", port=22, verdict=1, syn=True, ack=False, ts=1_700_000_000, tcp=True,
              dst_ep=WORLD_DST):
    flags = (hubble._vi(2, 1) if syn else b"") + (hubble._vi(5, 1) if ack else b"")
    l4 = hubble._ld(1 if tcp else 2, hubble._vi(2, port) + (hubble._ld(3, flags) if tcp else b""))
    return (hubble._ld(1, hubble._vi(1, ts)) + hubble._vi(2, verdict) + hubble._ld(5, hubble._ld(2, dst.encode()))
            + hubble._ld(6, l4) + hubble._ld(8, hubble._vi(1, 9) + hubble._ld(3, ns.encode()))
            + (hubble._ld(9, dst_ep) if dst_ep is not None else b""))


def test_parse_flow_new_connection_and_filters():
    r = hubble.parse_flow(make_flow(), "app-")
    assert (r.namespace, r.dst, r.dst_port, r.verdict, r.new_connection) == ("app-5", "198.51.100.7", 22, "forwarded", True)
    assert hubble.parse_flow(make_flow(ack=True), "app-") is None  # SYN-ACK is a reply
    assert hubble.parse_flow(make_flow(syn=False), "app-") is None
    assert hubble.parse_flow(make_flow(ns="kube-system"), "app-") is None
    d = hubble.parse_flow(make_flow(verdict=2, syn=False, port=25, tcp=False), "app-")
    assert (d.verdict, d.dst_port, d.new_connection) == ("dropped", 25, False)
    assert hubble.parse_flow(make_flow(dst_ep=CIDR_WORLD_DST), "app-") is not None  # per-CIDR world identity counts
    assert hubble.parse_flow(make_flow(dst_ep=IN_CLUSTER_DST), "app-") is None  # in-cluster destination is not internet
    assert hubble.parse_flow(make_flow(dst_ep=None), "app-") is None


def test_build_request_follows_and_has_prefix_and_no_since():
    req = hubble.build_request("app-")
    fields = list(hubble._fields(req))
    assert fields[0] == (3, 0, 1)  # GetFlowsRequest.follow = true
    filters = [v for f, _, v in fields if f == 6]
    assert len(filters) == 2
    for flt in filters:
        sub = list(hubble._fields(flt))
        assert (2, 2, b"/app-") in [(f, w, bytes(v)) if w == 2 else (f, w, v) for f, w, v in sub]  # any-namespace pod prefix
        assert not any(f == 20 for f, _, _ in sub)  # no destination_identity filter (misses per-CIDR world ids)
    tcp_flags = [bytes(v) for f, w, v in hubble._fields(filters[0]) if f == 23]
    assert tcp_flags == [hubble._vi(2, 1)]  # FlowFilter.tcp_flags = 23, TCPFlags.SYN = 2
    assert not any(f in (1, 7) for f, _, _ in fields)  # no number, no since


def _serve(handler):
    """In-process grpclib server for GetFlows; returns (box, stop)."""
    from grpclib.const import Cardinality, Handler
    from grpclib.server import Server

    class Codec:
        __content_subtype__ = "proto"

        def encode(self, m, t):
            return m

        def decode(self, d, t):
            return d

    loop = asyncio.new_event_loop()
    ready = threading.Event()
    box = {}

    async def serve():
        server = Server([type("S", (), {"__mapping__": lambda self: {hubble._METHOD: Handler(
            handler, Cardinality.UNARY_STREAM, bytes, bytes)}})()], codec=Codec())
        await server.start("127.0.0.1", 0)
        box["server"], box["port"] = server, server._server.sockets[0].getsockname()[1]
        ready.set()
        await server.wait_closed()

    t = threading.Thread(target=lambda: loop.run_until_complete(serve()), daemon=True)
    t.start()
    assert ready.wait(10)

    def stop():
        loop.call_soon_threadsafe(box["server"].close)
        t.join(5)

    return box, stop


def _collect(addr, n):
    async def go():
        got = []
        gen = hubble.HubbleFlowSource(addr).stream()
        try:
            async for item in gen:
                if item is not None:
                    got.append(item)
                if len(got) >= n:
                    break
        finally:
            await gen.aclose()
        return got

    return asyncio.run(asyncio.wait_for(go(), 10))


def test_real_grpc_follow_stream_against_in_process_server():
    flows = [make_flow(dst=f"198.51.100.{i}", ts=1_700_000_000 + i) for i in range(5)]
    seen = {}

    async def handler(stream):
        seen["req"] = await stream.recv_message()
        await stream.send_message(hubble._ld(2, b"\x08\x01"))  # a non-flow message (node status) is skipped
        for f in flows:
            await stream.send_message(hubble._ld(1, f))
        await asyncio.sleep(30)  # follow=true: the server keeps the stream open

    box, stop = _serve(handler)
    try:
        got = _collect(f"127.0.0.1:{box['port']}", 5)
        assert [f.dst for f in got] == [f"198.51.100.{i}" for i in range(5)]
        assert list(hubble._fields(seen["req"]))[0] == (3, 0, 1)
    finally:
        stop()


def test_real_stream_closed_by_relay_is_a_flow_source_error():
    async def handler(stream):
        await stream.recv_message()  # returns without messages: the stream ends

    box, stop = _serve(handler)
    try:
        with pytest.raises(FlowSourceError):
            _collect(f"127.0.0.1:{box['port']}", 1)
    finally:
        stop()


def test_real_source_unreachable_maps_to_flow_source_error():
    with pytest.raises(FlowSourceError):
        _collect("127.0.0.1:1", 1)


def test_deleted_app_namespace_does_not_alert(db_session):
    from tests.test_abuse_signals import make_app
    gone, live = make_app(db_session), make_app(db_session)
    gone.deleted_at = NOW
    db_session.commit()
    run(db_session, conns(f"app-{gone.id}", config.ABUSE_SCAN_DISTINCT_DSTS) + conns(f"app-{live.id}", config.ABUSE_SCAN_DISTINCT_DSTS))
    assert {a.subject_id for a in alerts(db_session)} == {str(live.id)}
