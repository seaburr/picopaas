"""Conditional GET helper: weak ETag over the serialized body, 304 when If-None-Match matches.

Per-user data only: responses are `Cache-Control: private, no-cache` (browser revalidates every time, never a
shared cache) and the user id is mixed into the hash so two users can never share a validator.
"""
import hashlib
import json
import re
from typing import Any

from fastapi import Request, Response
from fastapi.encoders import jsonable_encoder

CACHE_CONTROL = "private, no-cache"
_TAG_RE = re.compile(r'(?:W/)?"[^"]*"')


def _weak(tag: str) -> str:
    return tag[2:] if tag.startswith("W/") else tag


def conditional_json(request: Request, user_id: int, data: Any) -> Response:
    """Serialize `data` (pydantic models, lists, dicts), tag it, and answer 304 without a body on a match."""
    payload = jsonable_encoder(data)
    body = json.dumps(payload, separators=(",", ":"), ensure_ascii=False, sort_keys=True).encode()
    digest = hashlib.sha256(str(user_id).encode() + b"\0" + body).hexdigest()[:32]
    etag = f'W/"{digest}"'
    headers = {"ETag": etag, "Cache-Control": CACHE_CONTROL, "Vary": "Cookie, Authorization"}
    sent = request.headers.get("if-none-match", "")
    if sent.strip() == "*" or any(_weak(t) == _weak(etag) for t in _TAG_RE.findall(sent)):
        return Response(status_code=304, headers=headers)
    return Response(content=body, media_type="application/json", headers=headers)
