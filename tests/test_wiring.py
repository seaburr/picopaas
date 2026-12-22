"""GET /apps/{id}/wiring: the aggregate behind the App health wiring diagram."""
from contextlib import contextmanager
from datetime import timedelta

from sqlalchemy import event

from app import config, crypto, models
from app.config import APP_DOMAIN
from tests.conftest import utcnow_naive
from tests.test_backups import APP, _ghost_like, admin, on, other, user  # noqa: F401


@contextmanager
def count_statements(bind):
    stmts = []

    def _before(conn, cursor, statement, params, context, executemany):
        stmts.append(statement)

    event.listen(bind, "before_cursor_execute", _before)
    try:
        yield stmts
    finally:
        event.remove(bind, "before_cursor_execute", _before)


def nodes(body):
    return {n["id"]: n for n in body["nodes"]}


def full_app(user, db_session):
    aid = _ghost_like(user, db_session, "devlog")
    app = db_session.get(models.App, aid)
    app.volume_size_gi, app.volume_phase, app.volume_used_bytes = 1, "bound", 1000
    app.database.size_bytes, app.storage.size_bytes = 4096, 2048
    cfg_now = utcnow_naive()
    db_session.add(models.AppMetricSample(app_id=aid, ts=cfg_now - timedelta(minutes=1), cpu_m=10, mem_mi=100, pods=1))
    db_session.add(models.AppMetricSample(app_id=aid, ts=cfg_now, cpu_m=20, mem_mi=120, pods=1))
    db_session.add(models.AppImageHistory(app_id=aid, digest="sha256:" + "a" * 64, image_ref="x", created_at=cfg_now))
    db_session.commit()
    return aid


def test_owner_sees_every_node_kind(on, user, db_session):
    aid = full_app(user, db_session)
    r = user.get(f"/apps/{aid}/wiring")
    assert r.status_code == 200, r.text
    body = r.json()
    n = nodes(body)
    assert {"db", "bucket", "volume", "backups"} <= set(n)
    assert [k for k in n if k.startswith("domain:") and k.endswith(f".{APP_DOMAIN}")]
    assert n["db"]["detail"]["engine"] == "mysql" and n["db"]["detail"]["used_bytes"] == 4096
    assert n["db"]["detail"]["cap_bytes"] > 0 and n["db"]["link"] == {"page": "settings", "anchor": "database", "app_id": aid}
    assert n["bucket"]["detail"]["used_bytes"] == 2048
    assert n["volume"]["detail"]["size_gi"] == 1 and n["volume"]["detail"]["used_bytes"] == 1000
    assert n["backups"]["detail"]["enabled"] is True and set(n["backups"]["detail"]["kinds"]) >= {"db", "bucket"}
    assert n["backups"]["link"]["page"] == "backups"
    kinds = {(e["from"], e["to"], e["kind"]) for e in body["edges"]}
    assert (f"app:{aid}", "db", "uses") in kinds and ("db", "backups", "backed_up_to") in kinds
    assert any(e["kind"] == "routes" and e["to"] == f"app:{aid}" for e in body["edges"])
    a = body["app"]
    assert a["id"] == aid and a["name"] == "devlog" and a["replicas"] == 1 and a["cpu_m_limit"] > 0 and a["memory_mb_limit"] > 0
    assert a["latest_cpu_m"] == 20 and a["latest_memory_mb"] == 120 and [p["cpu_m"] for p in a["series"]] == [10, 20]
    assert a["last_deploy_at"] is not None and a["restarts"] == 0 and a["url"].startswith("https://")


def test_postgres_engine_label(on, user, db_session):
    aid = _ghost_like(user, db_session, "pg")
    db_session.get(models.App, aid).db_engine = "pg"
    db_session.commit()
    assert nodes(user.get(f"/apps/{aid}/wiring").json())["db"]["detail"]["engine"] == "postgres"


def test_minimal_app_is_only_app_and_domain(on, user, db_session):
    aid = user.post("/apps", json={**APP, "name": "bare"}).json()["id"]
    body = user.get(f"/apps/{aid}/wiring").json()
    assert [n["kind"] for n in body["nodes"]] == ["domain", "service"]
    assert body["nodes"][0]["link"]["page"] == "settings"
    assert [(e["from"], e["to"]) for e in body["edges"]] == [(body["nodes"][0]["id"], "service"), ("service", f"app:{aid}")]
    assert body["app"]["latest_cpu_m"] is None and body["app"]["series"] == []


def test_custom_domain_status_and_series_cap(on, user, db_session, monkeypatch):
    monkeypatch.setattr(config, "WIRING_SERIES_POINTS", 3)
    aid = user.post("/apps", json={**APP, "name": "dom"}).json()["id"]
    app = db_session.get(models.App, aid)
    app.custom_domain, app.custom_domain_status = "www.example.org", "pending"
    now = utcnow_naive()
    for i in range(5):
        db_session.add(models.AppMetricSample(app_id=aid, ts=now + timedelta(seconds=i), cpu_m=i, mem_mi=i))
    db_session.commit()
    body = user.get(f"/apps/{aid}/wiring").json()
    assert nodes(body)["domain:www.example.org"]["status"] == "pending_dns"
    assert [p["cpu_m"] for p in body["app"]["series"]] == [2, 3, 4]


def _env(user, aid, key, value, secret=False):
    cur = user.get(f"/apps/{aid}").json()
    env = [{"key": e["key"], "value": e["value"], "is_secret": False} for e in cur["env"] if not e["is_secret"]]
    return user.patch(f"/apps/{aid}", json={"env": env + [{"key": key, "value": value, "is_secret": secret}]})


def test_references_visible_and_invisible_apps(on, user, other, db_session):
    mine = user.post("/apps", json={**APP, "name": "api"}).json()
    theirs = other.post("/apps", json={**APP, "name": "secretsvc"}).json()
    src = user.post("/apps", json={**APP, "name": "front"}).json()["id"]
    r = _env(user, src, "API_URL", f"https://{mine['hostname']}/v1")
    assert r.status_code == 200, r.text
    r = _env(user, src, "OTHER_URL", f"https://{theirs['hostname']}")
    assert r.status_code == 200, r.text
    body = user.get(f"/apps/{src}/wiring").json()
    n = nodes(body)
    assert f"app:{mine['id']}" in n and n[f"app:{mine['id']}"]["label"] == "api"
    assert n[f"app:{mine['id']}"]["link"] == {"page": "health", "anchor": None, "app_id": mine["id"]}
    assert f"app:{theirs['id']}" not in n and "secretsvc" not in str(body) and theirs["hostname"] not in str(body)
    (ref,) = [e for e in body["edges"] if e["kind"] == "references"]
    assert ref == {"from": f"app:{src}", "to": f"app:{mine['id']}", "kind": "references", "label": "API_URL"}


def test_secret_env_values_are_not_scanned(on, user, db_session):
    mine = user.post("/apps", json={**APP, "name": "api"}).json()
    src = user.post("/apps", json={**APP, "name": "front"}).json()["id"]
    assert _env(user, src, "API_URL", f"https://{mine['hostname']}", secret=True).status_code == 200
    assert not [e for e in user.get(f"/apps/{src}/wiring").json()["edges"] if e["kind"] == "references"]


def test_non_member_404_and_anonymous_401(on, user, other, make_client, db_session):
    aid = user.post("/apps", json={**APP, "name": "mine"}).json()["id"]
    assert other.get(f"/apps/{aid}/wiring").status_code == 404
    assert make_client().get(f"/apps/{aid}/wiring").status_code == 401
    assert user.get("/apps/999999/wiring").status_code == 404


def test_platform_admin_can_read_any_app(on, user, admin, db_session):
    aid = user.post("/apps", json={**APP, "name": "mine"}).json()["id"]
    assert admin.get(f"/apps/{aid}/wiring").status_code == 200


def test_suspended_app_still_readable_suspended_project_too(on, user, db_session):
    aid = user.post("/apps", json={**APP, "name": "mine"}).json()["id"]
    app = db_session.get(models.App, aid)
    app.status = "suspended"
    db_session.commit()
    r = user.get(f"/apps/{aid}/wiring")
    assert r.status_code == 200 and r.json()["app"]["health"] == "suspended"
    db_session.get(models.Project, app.project_id).status = "suspended"
    db_session.commit()
    assert user.get(f"/apps/{aid}/wiring").status_code == 200  # reads stay open, like every other GET


def test_backups_node_absent_when_feature_off(user, db_session):
    aid = _ghost_like(user, db_session, "devlog")
    assert "backups" not in nodes(user.get(f"/apps/{aid}/wiring").json())


def test_query_count_is_small_and_flat(on, user, db_session):
    aid = full_app(user, db_session)
    for i in range(5):
        user.post("/apps", json={**APP, "name": f"extra{i}"})
    db_session.expire_all()
    with count_statements(db_session.get_bind()) as stmts:
        assert user.get(f"/apps/{aid}/wiring").status_code == 200
    assert len(stmts) <= 30, len(stmts)


def test_domain_status_vocabulary_and_custom_records(on, user, db_session):
    aid = user.post("/apps", json={**APP, "name": "vocab"}).json()["id"]
    app = db_session.get(models.App, aid)
    app.platform_subdomain = "vocab-pf"
    app.custom_domain, app.custom_domain_status, app.custom_domain_token = "www.example.org", "pending", "not-the-token-value"
    db_session.commit()

    def doms():
        return {n["detail"]["type"]: n for n in user.get(f"/apps/{aid}/wiring").json()["nodes"] if n["kind"] == "domain"}

    d = doms()
    assert d["default"]["status"] == "serving" and d["platform"]["status"] == "serving"
    assert d["custom"]["status"] == "pending_dns"
    c = d["custom"]["detail"]
    assert c["cname_host"] == "www.example.org" and c["cname_target"] == config.CUSTOM_DOMAIN_CNAME_TARGET
    assert c["txt_host"] == f"{config.CUSTOM_DOMAIN_CHALLENGE_LABEL}.www.example.org" and c["error"] is None
    assert d["default"]["detail"]["host"].endswith(f".{APP_DOMAIN}") and "cname_target" not in d["default"]["detail"]
    app.custom_domain_status, app.custom_domain_verified_at = "active", utcnow_naive()
    db_session.commit()
    assert doms()["custom"]["status"] == "serving" and doms()["custom"]["detail"]["verified_at"]
    app.custom_domain_status, app.custom_domain_error = "error", "TXT record not found"
    db_session.commit()
    assert doms()["custom"]["status"] == "failed" and doms()["custom"]["detail"]["error"] == "TXT record not found"


def test_node_detail_fields_and_env_names(on, user, db_session):
    aid = full_app(user, db_session)
    app = db_session.get(models.App, aid)
    app.volume_used_at = utcnow_naive()
    cfg = db_session.get(models.AppBackupConfig, aid) or models.AppBackupConfig(app_id=aid)
    cfg.db_last_backup_at, cfg.db_last_status = utcnow_naive(), "succeeded"
    db_session.add(cfg)
    db_session.commit()
    assert user.patch(f"/apps/{aid}", json={"env": [
        {"key": "DATABASE_URL", "value": "${{ db.url }}", "is_secret": True},
        {"key": "DB_NAME", "value": "${{ db.name }}", "is_secret": False},
        {"key": "S3_BUCKET", "value": "${{ storage.bucket }}", "is_secret": False},
        {"key": "PLAIN", "value": "x", "is_secret": False}]}).status_code == 200
    body = user.get(f"/apps/{aid}/wiring").json()
    n = nodes(body)
    d = n["db"]["detail"]
    assert d["db_name"] == app.database.db_name and d["db_user"] == app.database.db_user
    assert d["env_vars"] == ["DATABASE_URL", "DB_NAME"] and d["last_backup_status"] == "succeeded" and d["last_backup_at"]
    b = n["bucket"]["detail"]
    assert b["bucket"] == app.storage.bucket and b["region"] == app.storage.region and b["endpoint"] == app.storage.endpoint
    assert b["env_vars"] == ["S3_BUCKET"] and "last_backup_at" in b
    assert n["volume"]["detail"]["used_at"] is not None
    assert {(e["from"], e["to"]) for e in body["edges"] if e["kind"] == "backed_up_to"} >= {("db", "backups"), ("bucket", "backups")}


def test_no_secret_value_in_response(on, user, db_session):
    aid = full_app(user, db_session)
    app = db_session.get(models.App, aid)
    app.custom_domain, app.custom_domain_status = "www.example.org", "pending"
    app.custom_domain_token = "token-marker-zq81"
    app.database.password_encrypted = crypto.encrypt("pw-marker-zq82")
    app.storage.access_key = "ak-marker-zq83"
    app.storage.secret_key_encrypted = crypto.encrypt("sk-marker-zq84")
    db_session.commit()
    assert user.patch(f"/apps/{aid}", json={"env": [{"key": "TOKEN_ENV", "value": "env-marker-zq85 ${{ db.password }}", "is_secret": True}]}).status_code == 200
    text = user.get(f"/apps/{aid}/wiring").text
    for marker in ("marker-zq8", "password_encrypted", "secret_key", "custom_domain_token"):
        assert marker not in text
    assert "TOKEN_ENV" in text  # the name is shown, the value never


def test_per_pod_usage_with_several_replicas(on, user, db_session):
    aid = user.post("/apps", json={**APP, "name": "scaled"}).json()["id"]
    app = db_session.get(models.App, aid)
    app.replicas = 3
    now = utcnow_naive()
    db_session.add(models.AppMetricSample(app_id=aid, ts=now - timedelta(minutes=1), cpu_m=100, mem_mi=200, pods=1))
    db_session.add(models.AppMetricSample(app_id=aid, ts=now, cpu_m=300, mem_mi=600, pods=3))
    db_session.commit()
    a = user.get(f"/apps/{aid}/wiring").json()["app"]
    assert a["replicas"] == 3 and a["latest_pods"] == 3
    assert a["latest_cpu_m"] == 300 and a["latest_memory_mb"] == 600  # totals stay totals
    assert a["latest_cpu_m_per_pod"] == 100 and a["latest_memory_mb_per_pod"] == 200
    assert [p["pods"] for p in a["series"]] == [1, 3]


def test_per_pod_fields_without_samples(on, user, db_session):
    aid = user.post("/apps", json={**APP, "name": "nosamples"}).json()["id"]
    a = user.get(f"/apps/{aid}/wiring").json()["app"]
    assert a["latest_pods"] == 1 and a["latest_cpu_m_per_pod"] is None and a["latest_memory_mb_per_pod"] is None


def test_service_node_between_domains_and_app(on, user, db_session):
    aid = user.post("/apps", json={**APP, "name": "svc"}).json()["id"]
    app = db_session.get(models.App, aid)
    app.replicas = 3
    now = utcnow_naive()
    db_session.add(models.AppMetricSample(app_id=aid, ts=now, cpu_m=3, mem_mi=3, pods=2))
    db_session.commit()
    body = user.get(f"/apps/{aid}/wiring").json()
    svc = nodes(body)["service"]
    d = svc["detail"]
    assert svc["kind"] == "service" and svc["status"] == "scaling" and svc["link"] is None
    assert d["name"] == f"app-{aid}" and d["dns"] == f"app-{aid}.app-{aid}.svc.cluster.local"
    assert d["port"] == d["target_port"] == APP["port"] and d["desired"] == 3 and d["ready"] == 2
    assert d["ready_source"] == "latest metric sample"
    edges = {(e["from"], e["to"], e["kind"]) for e in body["edges"]}
    assert ("service", f"app:{aid}", "routes") in edges
    assert all(to == "service" for fr, to, k in edges if fr.startswith("domain:"))
    db_session.add(models.AppMetricSample(app_id=aid, ts=now + timedelta(seconds=30), cpu_m=3, mem_mi=3, pods=3))
    db_session.commit()
    assert nodes(user.get(f"/apps/{aid}/wiring").json())["service"]["status"] == "serving"


def test_service_without_samples_is_pending(on, user):
    aid = user.post("/apps", json={**APP, "name": "nosvc"}).json()["id"]
    d = nodes(user.get(f"/apps/{aid}/wiring").json())["service"]
    assert d["status"] == "pending" and d["detail"]["ready"] is None and d["detail"]["desired"] == 1


def test_sleeping_app_reports_sleeping_not_starting(on, user, db_session):
    aid = user.post("/apps", json={**APP, "name": "napper"}).json()["id"]
    app = db_session.get(models.App, aid)
    app.status, app.sleeping = "sleeping", True
    db_session.commit()
    r = user.get(f"/apps/{aid}/wiring")
    assert r.status_code == 200 and r.json()["app"]["health"] == "sleeping"
