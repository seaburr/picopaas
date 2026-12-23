"""Outbound abuse alerts from Hubble flows (app/abuse_flows.py): fake FlowSource for the rules, the real wire codec and
the real grpclib transport against an in-process server for providers/hubble.py."""
import asyncio
import logging
import threading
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
    monkeypatch.setattr(abuse_flows, "_relay_down", False)


def conns(ns, n_dsts, port=443, per=1, at=None):
    at = at or NOW - timedelta(minutes=1)
    return [FlowRecord(ns, f"198.51.{i // 250}.{i % 250}", port, "forwarded", at) for i in range(n_dsts) for _ in range(per)]


def alerts(db, kind=None):
    q = db.query(models.SecurityAlert)
    if kind:
        q = q.filter(models.SecurityAlert.kind == kind)
    return q.order_by(models.SecurityAlert.id).all()


def test_host_scan_high_and_no_ips_in_evidence(db_session):
    src = FakeFlowSource(conns("app-7", config.ABUSE_SCAN_DISTINCT_DSTS))
    assert abuse_flows.run(db_session, src, NOW) == 1
    (a,) = alerts(db_session)
    assert (a.kind, a.severity, a.subject_type, a.subject_id) == ("outbound_host_scan", "high", "app", "7")
    assert a.evidence["distinct_destinations"] == config.ABUSE_SCAN_DISTINCT_DSTS
    assert a.evidence["app_id"] == 7 and a.evidence["top_ports"] == [443]
    assert "198.51" not in str(a.evidence) + a.message
    assert src.calls and src.calls[0][1] == config.ABUSE_FLOWS_MAX_FLOWS


def test_just_under_host_scan_threshold_is_quiet(db_session):
    src = FakeFlowSource(conns("app-7", config.ABUSE_SCAN_DISTINCT_DSTS - 1))
    assert abuse_flows.run(db_session, src, NOW) == 0
    assert alerts(db_session) == []


def test_port_scan_few_hosts(db_session):
    flows = [FlowRecord("app-8", "203.0.113.5", p, "forwarded", NOW - timedelta(minutes=1))
             for p in range(1, config.ABUSE_SCAN_DISTINCT_PORTS + 1)]
    abuse_flows.run(db_session, FakeFlowSource(flows), NOW)
    (a,) = alerts(db_session)
    assert (a.kind, a.severity, a.subject_id) == ("outbound_port_scan", "high", "8")
    assert a.evidence["distinct_ports"] == config.ABUSE_SCAN_DISTINCT_PORTS and len(a.evidence["top_ports"]) <= 3


def test_many_ports_on_many_hosts_is_not_a_port_scan(db_session):
    flows = [FlowRecord("app-8", f"203.0.113.{i}", 1000 + i, "forwarded", NOW - timedelta(minutes=1))
             for i in range(config.ABUSE_SCAN_PORT_MAX_HOSTS + 1)]
    flows += [FlowRecord("app-8", "203.0.113.1", 2000 + i, "forwarded", NOW - timedelta(minutes=1)) for i in range(120)]
    abuse_flows.run(db_session, FakeFlowSource(flows), NOW)
    assert alerts(db_session, "outbound_port_scan") == []


def test_brute_force_fanout_medium(db_session):
    abuse_flows.run(db_session, FakeFlowSource(conns("app-9", config.ABUSE_BRUTE_DISTINCT_DSTS, port=22)), NOW)
    (a,) = alerts(db_session)
    assert (a.kind, a.severity) == ("outbound_brute_force", "medium")
    assert a.evidence["brute_ports"] == [22] and a.evidence["brute_max_destinations"] == config.ABUSE_BRUTE_DISTINCT_DSTS


def test_brute_port_fanout_under_threshold_and_on_443_is_quiet(db_session):
    flows = conns("app-9", config.ABUSE_BRUTE_DISTINCT_DSTS - 1, port=22) + conns("app-9", 150, port=443)
    abuse_flows.run(db_session, FakeFlowSource(flows), NOW)
    assert alerts(db_session) == []


def test_dropped_attempts_low(db_session):
    flows = [FlowRecord("app-3", "192.0.2.9", 25, "dropped", NOW - timedelta(minutes=2), new_connection=False)
             for _ in range(config.ABUSE_DROPPED_MIN)]
    abuse_flows.run(db_session, FakeFlowSource(flows), NOW)
    (a,) = alerts(db_session)
    assert (a.kind, a.severity, a.evidence["top_ports"]) == ("outbound_blocked_ports", "low", [25])
    assert "192.0.2.9" not in str(a.evidence) + a.message


def test_normal_app_no_alert(db_session):
    flows = (conns("app-4", 8, port=443, per=40) + conns("app-4", 1, port=3306, per=200)
             + [FlowRecord("app-4", "192.0.2.1", 25, "dropped", NOW, new_connection=False)] * 3)
    assert abuse_flows.run(db_session, FakeFlowSource(flows), NOW) == 0
    assert alerts(db_session) == []


def test_non_tenant_namespace_ignored(db_session):
    abuse_flows.run(db_session, FakeFlowSource(conns("kube-system", 300) + conns("app-x", 300)), NOW)
    assert alerts(db_session) == []


def test_disabled_does_not_call_relay(db_session, monkeypatch):
    monkeypatch.setattr(config, "ABUSE_FLOWS_ENABLED", False)
    src = FakeFlowSource(conns("app-7", 300))
    assert abuse_flows.run(db_session, src, NOW) == 0
    assert src.calls == []


def test_dedupe_merge_only_on_newer_evidence(db_session):
    src = FakeFlowSource(conns("app-7", 250, at=NOW - timedelta(minutes=3)))
    assert abuse_flows.run(db_session, src, NOW) == 1
    assert abuse_flows.run(db_session, src, NOW) == 0  # same flows again: nothing new
    src.flows = conns("app-7", 250, at=NOW - timedelta(minutes=1))
    assert abuse_flows.run(db_session, src, NOW) == 1
    (a,) = alerts(db_session)
    assert a.count == 2


def test_relay_unavailable_no_exception_logged_once(db_session, caplog):
    src = FakeFlowSource()
    src.error = FlowSourceError("hubble relay unavailable (OSError)")
    with caplog.at_level(logging.INFO, logger="app.abuse_flows"):
        assert abuse_flows.run(db_session, src, NOW) == 0
        assert abuse_flows.run(db_session, src, NOW) == 0
        warns = [r for r in caplog.records if r.levelno == logging.WARNING]
        assert len(warns) == 1
        src.error = None
        abuse_flows.run(db_session, src, NOW)
    assert any("reachable again" in r.getMessage() for r in caplog.records)
    assert alerts(db_session) == []


def test_job_wired_and_survives_relay_error(monkeypatch, db_session):
    src = FakeFlowSource()
    src.error = FlowSourceError("down")
    monkeypatch.setattr("app.dependencies.get_flow_source", lambda: src)
    monkeypatch.setattr(scheduler, "try_acquire_leader", lambda: True)
    scheduler.abuse_flows_job()
    assert src.calls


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


def test_build_request_has_prefix_world_identity_and_since():
    req = hubble.build_request(NOW, 500, "app-")
    fields = list(hubble._fields(req))
    assert fields[0] == (1, 0, 500)
    filters = [v for f, _, v in fields if f == 6]
    assert len(filters) == 2
    for flt in filters:
        sub = list(hubble._fields(flt))
        assert (2, 2, b"/app-") in [(f, w, bytes(v)) if w == 2 else (f, w, v) for f, w, v in sub]  # any-namespace pod prefix
        assert not any(f == 20 for f, _, _ in sub)  # no destination_identity filter (misses per-CIDR world ids)
    tcp_flags = [bytes(v) for f, w, v in hubble._fields(filters[0]) if f == 23]
    assert tcp_flags == [hubble._vi(2, 1)]  # FlowFilter.tcp_flags = 23, TCPFlags.SYN = 2
    assert any(f == 7 for f, _, _ in fields)


def test_real_grpc_transport_against_in_process_server():
    from grpclib.const import Cardinality, Handler
    from grpclib.server import Server

    flows = [make_flow(dst=f"198.51.100.{i}", ts=1_700_000_000 + i) for i in range(5)]
    seen = {}

    async def handler(stream):
        seen["req"] = await stream.recv_message()
        for f in flows:
            await stream.send_message(hubble._ld(1, f))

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
    try:
        got = hubble.HubbleFlowSource(f"127.0.0.1:{box['port']}").recent_flows(NOW - timedelta(minutes=5), 100)
        assert [f.dst for f in got] == [f"198.51.100.{i}" for i in range(5)]
        assert list(hubble._fields(seen["req"]))[0] == (1, 0, 100)
    finally:
        loop.call_soon_threadsafe(box["server"].close)
        t.join(5)


def test_real_source_unreachable_maps_to_flow_source_error():
    with pytest.raises(FlowSourceError):
        hubble.HubbleFlowSource("127.0.0.1:1").recent_flows(NOW - timedelta(minutes=5), 10)
