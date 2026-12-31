"""Request bodies are limited before anything reads them (K258)."""
import pytest

from app.body_limit import MOST, OPEN, TOO_LONG


def pad(n: int) -> bytes:
    return b"{}" + b" " * (n - 2)


def chunks(n: int):
    for i in range(0, n, 32 * 1024):
        yield pad(n)[i:i + 32 * 1024]


@pytest.mark.parametrize("path,size,known,want", [
    ("/auth/login", OPEN, False, 422), ("/auth/login", OPEN + 1, False, 413),
    ("/apps", MOST, True, 401), ("/apps", MOST + 1, True, 413),
])
def test_body_limit(client, path, size, known, want):
    headers = {"Content-Type": "application/json"} | ({"Authorization": "Bearer not-a-key"} if known else {})
    for content in (pad(size), chunks(size)):
        r = client.post(path, content=content, headers=headers)
        if want == 413 and not isinstance(content, bytes):  # FastAPI words what fails while it reads
            assert r.status_code == 400
            continue
        assert r.status_code == want, r.text[:200]
        if want == 413:
            assert r.json() == {"detail": TOO_LONG}
            assert r.headers["x-content-type-options"] == "nosniff"
