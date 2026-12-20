"""scrypt password hashing (standard library)."""
from __future__ import annotations

import base64
import hashlib
import hmac
import os
import threading

from .config import HASH_CONCURRENCY, HASH_WAIT_S, PASSWORD_MAX, SCRYPT_MAXMEM, SCRYPT_N, SCRYPT_P, SCRYPT_R

_sem = threading.BoundedSemaphore(HASH_CONCURRENCY)


class Busy(Exception):
    """No hash slot became free in time; the caller answers 503."""


def _b64(b: bytes) -> str:
    return base64.b64encode(b).decode("ascii")


def _scrypt(password: str, salt: bytes, n: int, r: int, p: int) -> bytes:
    if not _sem.acquire(timeout=HASH_WAIT_S):
        raise Busy()
    try:
        return hashlib.scrypt(password.encode("utf-8"), salt=salt, n=n, r=r, p=p, maxmem=SCRYPT_MAXMEM, dklen=32)
    finally:
        _sem.release()


def hash_password(password: str) -> str:
    salt = os.urandom(16)
    dk = _scrypt(password, salt, SCRYPT_N, SCRYPT_R, SCRYPT_P)
    return f"scrypt${SCRYPT_N}${SCRYPT_R}${SCRYPT_P}${_b64(salt)}${_b64(dk)}"


_dummy: str | None = None


def dummy_hash() -> str:
    """A hash with the real parameters, verified against when the account doesn't exist (timing)."""
    global _dummy
    if _dummy is None:
        _dummy = hash_password("not-the-password-dummy")
    return _dummy


def verify_password(password: str, stored: str) -> bool:
    try:
        scheme, n, r, p, salt, expected = stored.split("$")
        n, r, p = int(n), int(r), int(p)
        if scheme != "scrypt" or n > SCRYPT_N or r > SCRYPT_R or p > SCRYPT_P or n < 2:
            return False
        salt_b, exp_b = base64.b64decode(salt), base64.b64decode(expected)
    except Exception:
        return False
    dk = _scrypt(password[: PASSWORD_MAX + 1], salt_b, n, r, p)
    return hmac.compare_digest(dk, exp_b)
