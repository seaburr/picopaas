"""Real outbound notifier: one HTTPS POST through the registry's pinned client.

The destination name is resolved once at connect time and every address must be global (no loopback, private,
link-local, metadata or cluster ranges), so DNS rebinding between the save-time check and the send cannot reach an
internal host. No redirects are followed, there is no proxy from the environment, and the response body is never read.
"""
from __future__ import annotations

import logging

import httpx

from app import config
from app.providers.base import Notifier, NotifyError
from app.providers.registry import _pinned_client

log = logging.getLogger(__name__)


class HttpNotifier(Notifier):
    def __init__(self, client: httpx.Client | None = None) -> None:
        self._client = client or _pinned_client(httpx.Timeout(config.NOTIFY_TIMEOUT_SECONDS, connect=config.NOTIFY_CONNECT_TIMEOUT_SECONDS))

    def post(self, url: str, body: bytes, headers: dict[str, str]) -> int:
        if not url.lower().startswith("https://"):
            raise NotifyError("destination must use https", retryable=False)
        try:
            with self._client.stream("POST", url, content=body, headers=headers, follow_redirects=False) as resp:
                return resp.status_code  # body deliberately unread
        except httpx.TimeoutException as exc:
            raise NotifyError("timed out") from exc
        except Exception as exc:  # noqa: BLE001 - includes the pinned backend's refusal of non-public addresses
            log.info("notification post failed: %s", type(exc).__name__)
            raise NotifyError("destination not allowed or unreachable") from exc
