"""Real FlowSource: reads recent flows from the Cilium Hubble relay (observer.Observer/GetFlows, server-streaming gRPC).

Why grpclib and a hand-written codec instead of grpcio + generated stubs: grpcio is a ~12 MB wheel (plus protobuf and
generated pb2 files to vendor or build); grpclib is pure Python (~80 KB, deps h2/hpack/hyperframe/multidict, all with
cp315 wheels or pure) and the few protobuf fields we need are a page of wire-format code. The relay's server TLS is off
inside the cluster, so the channel is plaintext. Field numbers come from cilium api/v1/observer/observer.proto and
api/v1/flow/flow.proto (noted next to each use).
"""
from __future__ import annotations

import asyncio
import logging
from datetime import datetime, timezone
from typing import Iterator, Optional

from app import config
from app.providers.base import FlowRecord, FlowSource, FlowSourceError

log = logging.getLogger(__name__)

_METHOD = "/observer.Observer/GetFlows"
_WORLD_IDENTITIES = (2, 9, 10)  # reserved:world, world-ipv4, world-ipv6
_VERDICT_DROPPED = 2
_EGRESS = 2


# --- protobuf wire format (just what we need) ---------------------------------------------------------------------
def _varint(n: int) -> bytes:
    out = bytearray()
    while True:
        b = n & 0x7F
        n >>= 7
        out.append(b | (0x80 if n else 0))
        if not n:
            return bytes(out)


def _ld(field: int, payload: bytes) -> bytes:
    return _varint(field << 3 | 2) + _varint(len(payload)) + payload


def _vi(field: int, n: int) -> bytes:
    return _varint(field << 3) + _varint(n)


def _packed(field: int, values: list[int]) -> bytes:
    return _ld(field, b"".join(_varint(v) for v in values))


def _fields(buf: bytes) -> Iterator[tuple[int, int, object]]:
    """(field number, wire type, value): int for varint, bytes for length-delimited, bytes for fixed. Unknown wire
    types raise ValueError."""
    i, n = 0, len(buf)
    while i < n:
        key = shift = 0
        while True:
            b = buf[i]
            i += 1
            key |= (b & 0x7F) << shift
            shift += 7
            if not b & 0x80:
                break
        field, wt = key >> 3, key & 7
        if wt == 0:
            v = shift = 0
            while True:
                b = buf[i]
                i += 1
                v |= (b & 0x7F) << shift
                shift += 7
                if not b & 0x80:
                    break
            yield field, wt, v
        elif wt == 2:
            ln = shift = 0
            while True:
                b = buf[i]
                i += 1
                ln |= (b & 0x7F) << shift
                shift += 7
                if not b & 0x80:
                    break
            if i + ln > n:
                raise ValueError("truncated")
            yield field, wt, buf[i:i + ln]
            i += ln
        elif wt == 1:
            yield field, wt, buf[i:i + 8]
            i += 8
        elif wt == 5:
            yield field, wt, buf[i:i + 4]
            i += 4
        else:
            raise ValueError("wire type")


def _timestamp(dt: datetime) -> bytes:
    secs = int(dt.replace(tzinfo=timezone.utc).timestamp())
    return _vi(1, secs)


def build_request(since: datetime, max_flows: int, prefix: str) -> bytes:
    """GetFlowsRequest: number=1, whitelist=6 (FlowFilter, OR across filters), since=7 (Timestamp).
    FlowFilter: source_pod=2, verdict=5, protocol=12, reply=15, tcp_flags=23 (TCPFlags: SYN=2), traffic_direction=30.
    source_pod is "<namespace>/<pod prefix>"; a leading "/" means any namespace, and tenant pods are named like their
    namespace (app-<id>-...), so "/app-" selects tenant pods. A bare "app-" would mean pods in "default" (verified live
    2026-12-23). No destination_identity filter: internet traffic from tenant pods carries per-CIDR identities
    (>= 2^24, labelled reserved:world) because the egress policy uses CIDR rules, so matching only reserved identities
    2/9/10 misses it. World-ness is checked client-side from the destination labels in parse_flow.
    Filter A = new outbound TCP connections; filter B = outbound flows dropped by policy."""
    common = _ld(2, ("/" + prefix).encode()) + _packed(30, [_EGRESS])
    new_conn = common + _ld(12, b"tcp") + _packed(15, [0]) + _ld(23, _vi(2, 1))
    dropped = common + _packed(5, [_VERDICT_DROPPED])
    return _vi(1, max_flows) + _ld(6, new_conn) + _ld(6, dropped) + _ld(7, _timestamp(since))


def parse_flow(buf: bytes, prefix: str) -> Optional[FlowRecord]:
    """Flow -> FlowRecord, or None when it is not an egress flow from a tenant namespace to a destination we can count.
    Flow: time=1, verdict=2, IP=5 (destination=2), l4=6 (TCP=1, UDP=2; ports 1/2; TCP flags=3, SYN=2, ACK=5),
    source=8 (Endpoint namespace=3), destination=9 (Endpoint identity=2, labels=4). A destination counts as the
    internet when its identity is reserved world (2/9/10) or its labels include "reserved:world"."""
    at: Optional[datetime] = None
    verdict = 0
    dst = ""
    port = 0
    syn = ack = False
    is_tcp = False
    ns = ""
    world = False
    for f, wt, v in _fields(buf):
        if f == 1 and wt == 2:
            for tf, _, tv in _fields(v):
                if tf == 1:
                    at = datetime.fromtimestamp(int(tv), timezone.utc).replace(tzinfo=None)
        elif f == 2 and wt == 0:
            verdict = int(v)
        elif f == 5 and wt == 2:
            for tf, twt, tv in _fields(v):
                if tf == 2 and twt == 2:
                    dst = bytes(tv).decode("ascii", "ignore")
        elif f == 6 and wt == 2:
            for tf, twt, tv in _fields(v):
                if tf in (1, 2) and twt == 2:
                    is_tcp = tf == 1
                    for pf, pwt, pv in _fields(tv):
                        if pf == 2 and pwt == 0:
                            port = int(pv)
                        elif pf == 3 and pwt == 2 and is_tcp:
                            for ff, _, fv in _fields(pv):
                                syn = syn or (ff == 2 and fv == 1)
                                ack = ack or (ff == 5 and fv == 1)
        elif f == 8 and wt == 2:
            for tf, twt, tv in _fields(v):
                if tf == 3 and twt == 2:
                    ns = bytes(tv).decode("ascii", "ignore")
        elif f == 9 and wt == 2:
            for tf, twt, tv in _fields(v):
                if tf == 2 and twt == 0 and int(tv) in _WORLD_IDENTITIES:
                    world = True
                elif tf == 4 and twt == 2 and bytes(tv) == b"reserved:world":
                    world = True
    if not ns.startswith(prefix) or not dst or at is None or not world:
        return None
    dropped = verdict == _VERDICT_DROPPED
    if not dropped and not (is_tcp and syn and not ack):
        return None
    return FlowRecord(namespace=ns, dst=dst, dst_port=port, verdict="dropped" if dropped else "forwarded", at=at,
                      new_connection=bool(is_tcp and syn and not ack))


class _RawCodec:
    __content_subtype__ = "proto"

    def encode(self, message, message_type):
        return message

    def decode(self, data, message_type):
        return data


async def _fetch(addr: str, req: bytes, max_total: int, prefix: str) -> list[FlowRecord]:
    from grpclib.client import Channel
    from grpclib.const import Cardinality

    host, _, port = addr.rpartition(":")
    channel = Channel(host, int(port), codec=_RawCodec())
    out: list[FlowRecord] = []
    try:
        async with channel.request(_METHOD, Cardinality.UNARY_STREAM, bytes, bytes) as stream:
            await stream.send_message(req, end=True)
            async for raw in stream:
                for f, wt, v in _fields(raw):  # GetFlowsResponse: flow=1
                    if f == 1 and wt == 2:
                        try:
                            rec = parse_flow(bytes(v), prefix)
                        except (ValueError, IndexError, OverflowError, OSError):  # one malformed flow must not drop the batch
                            continue
                        if rec is not None:
                            out.append(rec)
                if len(out) >= max_total:
                    break
    finally:
        channel.close()
    return out


class HubbleFlowSource(FlowSource):
    def __init__(self, addr: Optional[str] = None) -> None:
        self.addr = addr or config.ABUSE_FLOWS_RELAY_ADDR

    def recent_flows(self, since: datetime, max_flows: int) -> list[FlowRecord]:
        req = build_request(since, max_flows, config.ABUSE_NAMESPACE_PREFIX)

        async def go() -> list[FlowRecord]:
            return await asyncio.wait_for(
                _fetch(self.addr, req, 2 * max_flows, config.ABUSE_NAMESPACE_PREFIX), config.ABUSE_FLOWS_TIMEOUT_S)

        try:
            return asyncio.run(go())
        except FlowSourceError:
            raise
        except Exception as e:  # relay down, timeout, protocol error, malformed flow: one safe message
            raise FlowSourceError(f"hubble relay unavailable ({type(e).__name__})") from None
