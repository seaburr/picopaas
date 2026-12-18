"""Mask stored secret values in anything shown or logged."""
import base64
import json
import re
import urllib.parse
from functools import lru_cache

from app import config

MASK = "[REDACTED]"


ENCODED_MIN = 6  # shortest secret whose encoded forms are masked (shorter ones would match ordinary text)


def _b64_forms(raw: bytes) -> set[str]:
    """Base64 (standard and URL-safe, unpadded) of `raw` as it appears inside a longer encoded blob: at each of the three
    byte alignments, keeping only the characters the neighbouring bytes cannot change."""
    out = set()
    for k in range(3):
        n = k + len(raw)
        enc = base64.b64encode(b"\0" * k + raw).decode().rstrip("=")
        keep_to = n // 3 * 4 + {0: 0, 1: 1, 2: 2}[n % 3]
        part = enc[{0: 0, 1: 2, 2: 3}[k]:keep_to]
        if len(part) >= ENCODED_MIN:
            out.add(part)
            out.add(part.replace("+", "-").replace("/", "_"))
    return out


def _lower_pct(q: str) -> str:
    return re.sub(r"%[0-9A-F]{2}", lambda m: m.group(0).lower(), q)


@lru_cache(maxsize=512)
def variants(secret: str) -> tuple[str, ...]:
    """The encoded spellings of one secret a preview or tool could print instead of the value itself: base64 (standard
    and URL-safe, any alignment, padded or not), hex, JSON and \\uXXXX escapes, percent-encoding and reversed. Longest
    first, so an overlap masks the biggest piece. Disguises that need arbitrary transforms (rot13, splitting) are out of scope."""
    if len(secret) < ENCODED_MIN:
        return ()
    raw = secret.encode()
    forms = _b64_forms(raw)
    forms |= {raw.hex(), raw.hex().upper(), json.dumps(secret)[1:-1],
              "".join(f"\\u{ord(c):04x}" for c in secret), "".join(f"\\u{ord(c):04X}" for c in secret),
              urllib.parse.quote(secret, safe=""), _lower_pct(urllib.parse.quote(secret, safe="")), urllib.parse.quote_plus(secret), secret[::-1]}
    forms |= {f for f in (base64.b64encode(raw).decode(), base64.urlsafe_b64encode(raw).decode())}
    forms.discard(secret)
    return tuple(sorted((f for f in forms if len(f) >= ENCODED_MIN), key=len, reverse=True))


def redact(text: str, secrets) -> str:
    """Mask each stored secret value and its encoded forms (see `variants`). Cost: one pass over the text per spelling,
    a fixed number of spellings per secret."""
    vals = sorted({x for x in secrets if x and len(x) >= 6}, key=len, reverse=True)
    for s in vals:
        text = text.replace(s, MASK)
    for s in vals:
        for v in variants(s):
            if v in text:
                text = text.replace(v, MASK)
    return text


def _clip(t: str, n: int = config.KAISEN_TRANSCRIPT_CLIP) -> str:
    return t if len(t) <= n else t[:n] + " …[truncated]"


def transcript_lines(messages: list, secrets) -> list[tuple[str, str]]:
    """Flatten stored messages into (role, text) pairs, redacted. Thinking blocks are not shown."""
    out = []
    for m in messages:
        content = m.get("content")
        if isinstance(content, str):
            out.append((m["role"], _clip(redact(content, secrets))))
            continue
        for b in content or []:
            t = b.get("type")
            if t == "text":
                txt = b.get("text", "")
            elif t == "tool_use":
                txt = f"[call] {b.get('name')} {json.dumps(b.get('input'), default=str)}"
            elif t == "server_tool_use":  # web search/fetch: show what was looked up, never the page bodies
                inp = b.get("input") or {}
                txt = (f"[web] searched for {inp.get('query')}" if b.get("name") == "web_search"
                       else f"[web] read {inp.get('url')}")
            elif t == "tool_result":
                c = b.get("content")
                txt = "[result] " + (c if isinstance(c, str) else json.dumps(c, default=str))
            else:
                continue
            out.append((m["role"], _clip(redact(txt, secrets))))
    return out
