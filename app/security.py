"""Password hashing, JWT session tokens, and API key hashing."""
import hashlib
import hmac
import secrets
from datetime import datetime, timedelta, timezone
from typing import Optional

import bcrypt
import jwt

from app.config import API_KEY_PREFIX, JWT_ALGORITHM, JWT_EXPIRE_DAYS, SECRET_KEY


def _pw_bytes(password: str) -> bytes:
    # bcrypt 5 raises on >72 bytes; bcrypt 4 (and every hash made before the 5.0 bump) truncated silently. Keep that.
    return password.encode()[:72]


def hash_password(password: str) -> str:
    return bcrypt.hashpw(_pw_bytes(password), bcrypt.gensalt()).decode()


def verify_password(plain: str, hashed: str) -> bool:
    try:
        return bcrypt.checkpw(_pw_bytes(plain), hashed.encode())
    except ValueError:
        return False


def _password_mark(password_hash: str) -> str:
    """Names the password a session was made with, without saying anything about it: a keyed hash of the bcrypt hash."""
    return hmac.new(SECRET_KEY.encode(), b"session-password:" + password_hash.encode(), hashlib.sha256).hexdigest()[:32]


def create_access_token(user_id: int, password_hash: str) -> str:
    """A session that ends after JWT_EXPIRE_DAYS, or as soon as the account gets another password."""
    expire = datetime.now(timezone.utc) + timedelta(days=JWT_EXPIRE_DAYS)
    return jwt.encode({"sub": str(user_id), "exp": expire, "pwd": _password_mark(password_hash)}, SECRET_KEY, algorithm=JWT_ALGORITHM)


def read_access_token(token: str) -> Optional[tuple[int, Optional[str]]]:
    """(user id, password mark) of a valid, unexpired session; check the mark with session_is_current."""
    try:
        payload = jwt.decode(token, SECRET_KEY, algorithms=[JWT_ALGORITHM])
        mark = payload.get("pwd")
        return int(payload["sub"]), None if mark is None else str(mark)
    except Exception:
        return None


def session_is_current(mark: Optional[str], password_hash: str) -> bool:
    """False once the password has changed. Sessions from before 2027-01-02 carry no mark; they run out within 7 days."""
    return mark is None or hmac.compare_digest(mark.encode(), _password_mark(password_hash).encode())


def generate_api_key() -> str:
    """Return a new plaintext API key. Store only hash_api_key(key), never this value."""
    return API_KEY_PREFIX + secrets.token_hex(32)


def hash_api_key(raw_key: str) -> str:
    return hashlib.sha256(raw_key.encode()).hexdigest()


def api_key_prefix_for_display(raw_key: str) -> str:
    """A short, non-secret prefix safe to store/display so a user can tell keys apart."""
    return raw_key[: len(API_KEY_PREFIX) + 8]
