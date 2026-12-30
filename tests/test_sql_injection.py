"""SQL injection through every input of every route: ids and tokens in the path, query parameters, and strings in the body.

The routes come from the server's own OpenAPI document, so a new route is covered as soon as it exists. An administrator
sends everything, which gets furthest into the code. The Go server has its own version of this, also on MySQL and
PostgreSQL (server/internal/httpapi/injection_test.go)."""
import json
from urllib.parse import quote

import pytest
from sqlalchemy import inspect, text

from app import dependencies, models
from app.main import app
from app.providers.fake import FakeBackupRunner, FakeFlowSource, FakeImageProcessor, FakeKubeProvider, FakeMySQLAdmin, FakeNotifier, FakeObjectStore
from app.routers import apps, backups, kaisen, kaisen_uploads
from tests.conftest import register_and_login

PAYLOADS = ["' OR '1'='1", "' OR 1=1 -- ", "1 OR 1=1", "'; UPDATE users SET role = 'platform_admin'; -- ", "'; DROP TABLE api_keys; -- ",
            "' UNION SELECT password_hash FROM users -- ", "\\", '"', "%", "a\x00b"]
SHARDS = 4
# They end the session or change the password the sweep logs in with. Their inputs are covered in test_login_and_signup.
SKIP = {"/auth/logout", "/auth/change-password", "/auth/login", "/auth/register"}


def _spec():
    if app.openapi_schema is None and not app.openapi_url:
        from fastapi.openapi.utils import get_openapi
        return get_openapi(title="x", version="1", routes=app.routes)
    return app.openapi()


def _operations():
    doc = _spec()
    return [(m.upper(), path, op, doc) for path, ops in sorted(doc["paths"].items()) for m, op in sorted(ops.items())
            if m in ("get", "post", "put", "patch", "delete") and path not in SKIP]


def _example(schema, doc, payload, depth=0):
    """A body for `schema` with `payload` in every free-text place."""
    if "$ref" in schema:
        return _example(doc["components"]["schemas"][schema["$ref"].rsplit("/", 1)[1]], doc, payload, depth + 1)
    for k in ("anyOf", "oneOf", "allOf"):
        if k in schema:
            return _example(next((s for s in schema[k] if s.get("type") != "null"), {}), doc, payload, depth + 1)
    if "enum" in schema or "const" in schema:
        return schema.get("const", (schema.get("enum") or [None])[0])
    kind = schema.get("type")
    if kind == "object" or "properties" in schema:
        return {} if depth > 6 else {k: _example(v, doc, payload, depth + 1) for k, v in schema.get("properties", {}).items()} or {payload: payload}
    if kind == "array":
        return [_example(schema.get("items", {}), doc, payload, depth + 1)]
    if kind in ("integer", "number"):
        return max(1, schema.get("minimum", 1))
    return False if kind == "boolean" else payload


@pytest.fixture(autouse=True)
def _no_real_services(monkeypatch):
    """An administrator with made-up input: nothing here may reach a cluster, a cloud account or the internet."""
    monkeypatch.setenv("KUBECONFIG", "/nonexistent/kubeconfig")
    kube, store, runner = FakeKubeProvider(), FakeObjectStore(), FakeBackupRunner()

    def refuse(*_a, **_k):
        raise AssertionError("the injection sweep reached a real service")
    fakes = {dependencies.get_kube: lambda: kube, dependencies.get_notifier: FakeNotifier, dependencies.get_flow_source: FakeFlowSource,
             dependencies.get_notify_resolver: lambda: lambda host: ["203.0.113.1"],
             apps.get_object_store: lambda: store, apps.get_mysql_admin_factory: lambda: lambda server: FakeMySQLAdmin(),
             backups.get_backup_runner: lambda: runner, kaisen_uploads.get_image_processor: FakeImageProcessor,
             kaisen.get_github_factory: lambda: refuse, kaisen.get_model_factory: lambda: refuse}
    for real, fake in fakes.items():
        monkeypatch.setitem(app.dependency_overrides, real, fake)


def _state(db):
    db.expire_all()
    return ([(u.id, u.email, u.role) for u in db.query(models.User).order_by(models.User.id)], sorted(inspect(db.connection()).get_table_names()))


@pytest.mark.parametrize("shard", range(SHARDS))
def test_every_input_of_every_route(make_client, db_session, shard):
    admin, other = make_client(), make_client()
    register_and_login(admin, "admin@example.com")
    other.post("/auth/register", json={"email": "two@example.com", "password": "not-the-password", "accept_terms": True})
    before = _state(db_session)
    operations = _operations()
    assert len(operations) > 180
    for method, path, op, doc in operations[shard::SHARDS]:
        params = op.get("parameters", [])
        content = op.get("requestBody", {}).get("content", {}).get("application/json")
        for p in PAYLOADS:
            def url(attack=None):
                out = path
                for x in params:
                    if x["in"] == "path":
                        out = out.replace("{" + x["name"] + "}", quote(p, safe="") if x["name"] == attack else "1" if x["name"] == "project_id" else "999")
                return out
            calls = [(url(x["name"]), None) for x in params if x["in"] == "path"]
            calls += [(url() + "?" + x["name"] + "=" + quote(p, safe=""), None) for x in params if x["in"] == "query"]
            if content:
                calls.append((url(), _example(content["schema"], doc, p)))
            for target, body in calls:
                body = body if body is not None or not content else _example(content["schema"], doc, "x")
                r = admin.request(method, target, json=body)
                where = f"{method} {target} {json.dumps(body)[:200]}"
                assert r.status_code not in (500, 502), f"{where}: {r.status_code} {r.text[:200]}"
                low = r.text.lower()
                assert "sqlite3" not in low and "sqlalchemy" not in low and "syntax error" not in low and "$2b$" not in low, where
        assert _state(db_session) == before, f"{method} {path} changed the accounts or the tables"


def test_login_and_signup(make_client, db_session):
    register_and_login(make_client(), "admin@example.com")
    before = _state(db_session)
    c = make_client()
    for p in PAYLOADS:
        for body in ({"email": p, "password": p}, {"email": "admin@example.com", "password": p}, {"email": f"{p}@example.com", "password": "x"}):
            assert c.post("/auth/login", json=body).status_code in (401, 422)
        assert c.post("/auth/register", json={"email": p, "password": "not-the-password", "accept_terms": True}).status_code == 422
        if p.isprintable():
            assert c.get("/api/keys", headers={"Authorization": f"Bearer {p}"}).status_code == 401
    assert _state(db_session) == before


def test_text_is_kept_and_found_literally(make_client, db_session):
    admin = make_client()
    register_and_login(admin, "admin@example.com")
    for p in PAYLOADS[:-1]:
        made = admin.post("/projects", json={"name": p})
        assert made.status_code == 201 and made.json()["name"] == p.strip()
        found = admin.get("/admin/projects", params={"q": p}).json()["items"]
        assert [x["name"] for x in found] == [p.strip()], p
        assert admin.delete(f"/projects/{made.json()['id']}").status_code == 204


def test_the_payloads_work(db_session):
    """Pasted into a query, they do what the tests above look for."""
    db_session.add_all([models.User(email=f"u{i}@example.com", password_hash="x", status="active") for i in range(2)])
    db_session.commit()
    pasted = "SELECT COUNT(*) FROM users WHERE email = '' OR '1'='1'"
    assert PAYLOADS[0] in pasted
    assert db_session.execute(text(pasted)).scalar() == 2
