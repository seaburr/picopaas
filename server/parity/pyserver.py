"""The Python server for run.sh: the real one, but with stand-ins for the services around it. The images are listed in the file
FAKE_REGISTRY, databases and buckets in FAKE_SERVICES. The cluster is a server of its own (parity/cluster) that both servers ask."""
import json
import os
from base64 import b64decode
from pathlib import Path
from types import SimpleNamespace
from urllib.parse import urlsplit

from fastapi import Depends
from starlette.routing import Mount
from starlette.staticfiles import StaticFiles

from app import main
from app.db import SessionLocal, get_db
from app.dependencies import get_db_server_checker, get_notifier, get_notify_resolver, get_registry
from app.kaisen.github import RealGitHub
from app.kaisen.llm import AnthropicClient
from app.main import app
from app.providers.backup import BackupRunnerError, KubeBackupRunner
from app.providers.base import ImageProcessError, MySQLAdminError, NotifyError, ObjectStoreError, ProcessedImage
from app.providers.dbcheck import DbServerCheckError
from app.providers.fake import FakeMySQLAdmin, FakeObjectStore, FakeRegistry
from app.routers.apps import get_mysql_admin_factory, get_object_store
from app.routers.backups import get_backup_runner
from app.routers.kaisen import get_github_factory, get_model_factory, get_push_runner
from app.routers.kaisen_uploads import get_image_processor

with open(os.environ["FAKE_SERVICES"], encoding="utf-8") as f:
    KNOWN = json.load(f)


class Breaking:
    """A fake whose calls fail for the apps listed as broken."""

    def __init__(self, fake, error, host=None):
        self.fake, self.error, self.host = fake, error, host

    def server_health(self):
        if self.host in KNOWN["refused"]:
            raise self.error("server_health failed (mysql error 1045)")
        return self.fake.server_health()

    def __getattr__(self, name):
        def call(app_id, *a, **kw):
            if f"{name} {app_id}" in KNOWN["broken"]:
                raise self.error("refused by the test")
            return getattr(self.fake, name)(app_id, *a, **kw)
        return call


DATABASES, BUCKETS = FakeMySQLAdmin(), FakeObjectStore()
for app_id, size in KNOWN["sizes"].items():
    DATABASES.create_db_user(int(app_id))
    DATABASES.sizes[int(app_id)] = size
for app_id, files in KNOWN["files"].items():
    BUCKETS.create_bucket_and_key(int(app_id))
    for key, size in files.items():
        BUCKETS.put_object(int(app_id), key, size)


class Signer(KubeBackupRunner):
    """Signs links as the real one does, for a bucket that nobody asks."""

    def __init__(self):
        pass

    def delete_exports(self, keys):
        if any(f"delete_exports {k}" in KNOWN["broken"] for k in keys):
            raise BackupRunnerError("refused by the test")


def registry():
    with open(os.environ["FAKE_REGISTRY"], encoding="utf-8") as f:
        known = json.load(f)
    failing = set(known.pop("failing"))
    fake = FakeRegistry(**known)
    fake.failing = failing
    return fake


def post(url, body, headers):
    status = KNOWN["answers"].get(urlsplit(url).path, 200)
    if status < 100:
        raise NotifyError("timed out" if status == 1 else "destination not allowed or unreachable")
    return status


def check(*, host, port, user, **_):
    if why := KNOWN["refused"].get(host):
        raise DbServerCheckError(f"Couldn't connect to {host}:{port} as {user}: {why}")


def picture(data, _hint):
    p = next((p for p in KNOWN["pictures"] if b64decode(p["input"]) == data), {"code": "corrupt", "text": "That image couldn't be read. It may be damaged; try exporting it again."})
    if "code" in p:
        raise ImageProcessError(p["code"], p["text"])
    return ProcessedImage(p["mime"], b64decode(p["data"]), p["width"], p["height"], p["notes"])


def model(key):
    client = AnthropicClient(key, sleep=lambda _: None)
    client.client = client.client.with_options(base_url=os.environ["PY_CLUSTER"] + "/model")
    return client


def at_once(db=Depends(get_db)):
    def run(job):
        db.commit()  # or the request goes on seeing what MySQL showed it before the job
        with SessionLocal() as s:
            job(s)
    return run


# The real clients, but for the address: parity/cluster stands in for GitHub and the model, and notes what they ask
app.dependency_overrides[get_github_factory] = lambda: lambda token: RealGitHub(token, base_url=os.environ["PY_CLUSTER"] + "/github")
app.dependency_overrides[get_model_factory] = lambda: model
app.dependency_overrides[get_push_runner] = at_once
app.dependency_overrides[get_db_server_checker] = lambda: SimpleNamespace(check=check)
app.dependency_overrides[get_notifier] = lambda: SimpleNamespace(post=post)
app.dependency_overrides[get_notify_resolver] = lambda: lambda host: KNOWN["names"].get(host, [])
app.dependency_overrides[get_registry] = registry
app.dependency_overrides[get_mysql_admin_factory] = lambda: lambda server: Breaking(DATABASES, MySQLAdminError, server.host)
app.dependency_overrides[get_object_store] = lambda: Breaking(BUCKETS, ObjectStoreError)
app.dependency_overrides[get_backup_runner] = Signer
app.dependency_overrides[get_image_processor] = lambda: SimpleNamespace(process=picture)
if static := os.environ.get("PARITY_STATIC"):  # the built frontend, for pages.py
    main._STATIC_DIR, main._INDEX_HTML = Path(static), Path(static, "index.html")
    app.router.routes.insert(0, Mount("/static", StaticFiles(directory=static), name="static"))
