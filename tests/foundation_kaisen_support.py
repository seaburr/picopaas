"""Helpers for the platform side of the Kaisen app foundation (F2): builds that turn the foundation on."""
import json

from app.kaisen import appfoundation, builder
from app.kaisen.models import KaisenFile
from tests.kaisen_helpers import db

FD_MANIFEST = {"runtime": "python", "start": "uvicorn main:app --host 0.0.0.0 --port $PORT", "database": "mysql",
               "foundation": {"version": 1, "signup": "closed", "roles": ["editor"]}}


def files_of(bid) -> dict[str, str]:
    s = db()
    s.expire_all()
    return {r.path: r.content for r in s.query(KaisenFile).filter_by(build_id=bid)}


def fd_files(manifest=None, extra=None):
    return {"kaisen.json": json.dumps(manifest or FD_MANIFEST), "main.py": "from fastapi import FastAPI\napp = FastAPI()\n",
            "requirements.txt": "uvicorn==0.56.0\n", **(extra or {})}


def fd_build(c, pid, name="Notes", manifest=None, extra=None, sync=True):
    """A build with the foundation on, the platform writer already run (as after the builder's kaisen.json write)."""
    from tests.test_kaisen_api import _add_files
    r = c.post("/kaisen/builds", json={"project_id": pid, "name": name, "brief": "A notes app with accounts"})
    assert r.status_code == 201, r.text
    bid = r.json()["id"]
    _add_files(bid, fd_files(manifest, extra))
    if sync:
        appfoundation.sync(db(), bid)
        db().commit()
    return bid


def tool(bid, name, **inp):
    s = db()
    try:
        return builder.exec_tool(builder.Workspace(s, bid), name, inp)
    finally:
        s.commit()
