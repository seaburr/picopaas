"""bcrypt 5 rejects >72-byte input; passwords up to PASSWORD_MAX must still hash and verify (truncated like bcrypt 4)."""
from app.security import hash_password, verify_password


def test_long_password_hashes_and_verifies():
    pw = "x" * 100
    assert verify_password(pw, hash_password(pw))
    assert not verify_password("y" * 100, hash_password(pw))


def test_legacy_hash_of_truncated_password_still_verifies():
    import bcrypt

    legacy = bcrypt.hashpw(b"a" * 72, bcrypt.gensalt()).decode()
    assert verify_password("a" * 90, legacy)
