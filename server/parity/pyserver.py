"""The Python server for run.sh: the real one, but with the images listed in the file FAKE_REGISTRY instead of real registries."""
import json
import os

from app.dependencies import get_registry
from app.main import app
from app.providers.fake import FakeRegistry


def registry():
    with open(os.environ["FAKE_REGISTRY"], encoding="utf-8") as f:
        known = json.load(f)
    failing = set(known.pop("failing"))
    fake = FakeRegistry(**known)
    fake.failing = failing
    return fake


app.dependency_overrides[get_registry] = registry
