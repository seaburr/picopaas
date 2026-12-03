"""Cloudflare's published proxy address ranges, pinned.

Sources, fetched 2026-12-02: https://www.cloudflare.com/ips-v4 and https://www.cloudflare.com/ips-v6.
Re-check these occasionally; Cloudflare changes them rarely. Used only by custom-domain verification
(app/custom_domains.py) to accept a host whose DNS answers are Cloudflare's proxy addresses.
"""
from __future__ import annotations

import ipaddress
from typing import Iterable

CLOUDFLARE_IPV4 = (
    "173.245.48.0/20",
    "103.21.244.0/22",
    "103.22.200.0/22",
    "103.31.4.0/22",
    "141.101.64.0/18",
    "108.162.192.0/18",
    "190.93.240.0/20",
    "188.114.96.0/20",
    "197.234.240.0/22",
    "198.41.128.0/17",
    "162.158.0.0/15",
    "104.16.0.0/13",
    "104.24.0.0/14",
    "172.64.0.0/13",
    "131.0.72.0/22",
)
CLOUDFLARE_IPV6 = (
    "2400:cb00::/32",
    "2606:4700::/32",
    "2803:f800::/32",
    "2405:b500::/32",
    "2405:8100::/32",
    "2a06:98c0::/29",
    "2c0f:f248::/32",
)

_NETWORKS = tuple(ipaddress.ip_network(n) for n in CLOUDFLARE_IPV4 + CLOUDFLARE_IPV6)


def _in_cloudflare(addr: str) -> bool:
    try:
        ip = ipaddress.ip_address(addr.strip())
    except (ValueError, AttributeError):
        return False
    return any(ip.version == net.version and ip in net for net in _NETWORKS)


def all_in_cloudflare(addrs: Iterable[str]) -> bool:
    """True only if addrs is non-empty and every address parses and lies in a pinned Cloudflare range."""
    items = list(addrs)
    return bool(items) and all(_in_cloudflare(a) for a in items)
