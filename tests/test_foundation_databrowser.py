import pytest
from sqlalchemy import Boolean, Column, Integer, LargeBinary, MetaData, String, Table, Text, insert, select

from tests.foundation_support import ADMIN_NEW, HDR, admin_client, client, make_app, settled_user
from foundation import config as C  # noqa: E402
from foundation import db as D  # noqa: E402


def books_app(tmp_path, register=True, **reg):
    app, fd = make_app(tmp_path)
    md = MetaData()
    books = Table("books", md, Column("id", Integer, primary_key=True), Column("title", String(20), nullable=False),
                  Column("notes", Text), Column("pages", Integer), Column("secret_note", String(50)),
                  Column("in_stock", Boolean, nullable=False, default=True), Column("blob", LargeBinary))
    md.create_all(fd.db.engine)
    with fd.db.engine.begin() as c:
        c.execute(insert(books), [{"id": i, "title": f"Book {i}", "pages": i * 10, "secret_note": "hidden", "in_stock": True}
                                  for i in range(1, 121)])
    if register:
        kw = dict(list_columns=["title", "pages"], search=["title"], editable=["title", "pages", "in_stock"], readonly=["notes"], deletable=True)
        kw.update(reg)
        fd.admin.register("books", **kw)
    return app, fd, books


def row(fd, books, i):
    with fd.db.engine.connect() as c:
        return c.execute(select(books).where(books.c.id == i)).first()


def audit_actions(fd):
    return [(a.action, a.actor, a.target) for a in fd.audit.page(0) if a.action.startswith("data_")]


def test_list_is_admin_only(tmp_path):
    app, fd, _ = books_app(tmp_path)
    assert client(app).get("/admin/data/books").status_code in (303, 401)
    user, _a, _pw = settled_user(app, "plainuser")
    assert user.get("/admin/data/books").status_code == 403
    assert user.get("/admin/data").status_code == 403
    assert user.post("/admin/data/books/row/1", data={"title": "x"}, headers=HDR).status_code == 403
    assert user.post("/admin/data/books/row/1/delete", headers=HDR).status_code == 403


def test_list_paging_search_and_nav(tmp_path):
    app, fd, _ = books_app(tmp_path)
    a = admin_client(app)
    r = a.get("/admin/data/books")
    assert r.status_code == 200 and "Book 1" in r.text and "Book 50" in r.text and "Book 51" not in r.text
    assert "hidden" not in r.text  # columns nobody named stay out
    assert "page=1" in r.text
    assert "Book 51" in a.get("/admin/data/books?page=1").text
    s = a.get("/admin/data/books?q=Book 99")
    assert "Book 99" in s.text and "Book 98" not in s.text
    assert "/admin/data" in a.get("/admin").text


def test_search_escapes_like_wildcards(tmp_path):
    app, fd, _ = books_app(tmp_path)
    a = admin_client(app)
    assert "Book 1<" not in a.get("/admin/data/books?q=%25").text  # a bare % matches nothing, not everything
    assert "<td>" not in a.get("/admin/data/books?q=%25").text.split("<tbody>")[1].split("</tbody>")[0]


def test_unregistered_and_fd_tables_are_404_or_refused(tmp_path):
    app, fd, _ = books_app(tmp_path)
    a = admin_client(app)
    for name in ("fd_users", "FD_USERS", "nope", "..%2Ffd_users", "books%20"):
        assert a.get(f"/admin/data/{name}").status_code == 404
    for name in ("fd_users", "FD_audit", "fd_"):
        with pytest.raises(ValueError):
            fd.admin.register(name)
    with pytest.raises(ValueError):
        fd.admin.register(D.users)


def test_identifiers_come_only_from_register(tmp_path):
    app, fd, books = books_app(tmp_path)
    a = admin_client(app)
    # a query string or form key naming another column or table changes nothing
    a.get("/admin/data/books?sort=secret_note&table=fd_users&col=pw_hash")
    r = a.post("/admin/data/books/row/1", data={"title": "T", "secret_note": "pwned", "id": "999", "pw_hash": "x"}, headers=HDR)
    assert r.status_code == 303
    got = row(fd, books, 1)
    assert got.title == "T" and got.secret_note == "hidden" and got.id == 1


def test_register_validates_columns_and_types(tmp_path):
    app, fd, books = books_app(tmp_path, register=False)
    with pytest.raises(ValueError, match="unknown column"):
        fd.admin.register("books", editable=["nope"])
    with pytest.raises(ValueError):
        fd.admin.register("books", editable=["blob"])
    with pytest.raises(ValueError):
        fd.admin.register("books", editable=["title"], readonly=["title"])
    with pytest.raises(ValueError):
        fd.admin.register("books", search=["in_stock"])
    with pytest.raises(ValueError):
        fd.admin.register("books; drop table x")
    fd.admin.register("books")
    with pytest.raises(ValueError, match="already"):
        fd.admin.register("books")


def test_no_editable_means_no_edit_and_no_create(tmp_path):
    app, fd, books = books_app(tmp_path, editable=None)
    a = admin_client(app)
    assert a.get("/admin/data/books/new").status_code == 404
    assert a.post("/admin/data/books/new", data={"title": "x"}, headers=HDR).status_code == 404
    assert "New row" not in a.get("/admin/data/books").text
    assert "<form action=\"/admin/data/books/row/1\"" not in a.get("/admin/data/books/row/1").text
    r = a.post("/admin/data/books/row/1", data={"title": "changed", "pages": "5"}, headers=HDR)
    assert r.status_code == 303 and row(fd, books, 1).title == "Book 1"  # nothing editable, nothing written


def test_detail_shows_only_named_columns_and_edit_updates_with_audit(tmp_path):
    app, fd, books = books_app(tmp_path)
    a = admin_client(app)
    d = a.get("/admin/data/books/row/3")
    assert d.status_code == 200 and "Book 3" in d.text and "hidden" not in d.text
    r = a.post("/admin/data/books/row/3", data={"title": "Renamed", "pages": "77", "in_stock": "false"}, headers=HDR)
    assert r.status_code == 303
    got = row(fd, books, 3)
    assert (got.title, got.pages, got.in_stock) == ("Renamed", 77, False)
    ev = audit_actions(fd)
    assert len(ev) == 1 and ev[0][0] == "data_edit" and ev[0][1] == "admin"
    assert ev[0][2].startswith("books#3:") and "in_stock" in ev[0][2] and "pages" in ev[0][2] and "title" in ev[0][2]
    assert "Renamed" not in ev[0][2] and "77" not in ev[0][2]


def test_readonly_and_unlisted_columns_are_never_written(tmp_path):
    app, fd, books = books_app(tmp_path)
    a = admin_client(app)
    a.post("/admin/data/books/row/2", data={"notes": "injected", "secret_note": "x", "title": "ok"}, headers=HDR)
    got = row(fd, books, 2)
    assert got.notes is None and got.secret_note == "hidden" and got.title == "ok"


def test_edit_validation_errors_write_nothing(tmp_path):
    app, fd, books = books_app(tmp_path)
    a = admin_client(app)
    for data in ({"pages": "abc"}, {"in_stock": ""}, {"title": "x" * 21}, {"in_stock": "maybe"}, {"title": ""}):
        before = row(fd, books, 4)
        r = a.post("/admin/data/books/row/4", data=data, headers=HDR)
        if data == {"title": ""}:
            assert r.status_code == 303  # an empty string is a valid non-null title
            continue
        assert r.status_code == 422, data
        assert tuple(row(fd, books, 4)) == tuple(before)
    assert audit_actions(fd) == [("data_edit", "admin", "books#4:title")]  # only the valid blank-title edit


def test_missing_row_404_and_bad_int_pk_404(tmp_path):
    app, fd, _ = books_app(tmp_path)
    a = admin_client(app)
    assert a.get("/admin/data/books/row/99999").status_code == 404
    assert a.get("/admin/data/books/row/abc").status_code == 404
    assert a.post("/admin/data/books/row/99999", data={"title": "x"}, headers=HDR).status_code == 404
    assert a.post("/admin/data/books/row/99999/delete", data={"admin_password": ADMIN_NEW}, headers=HDR).status_code == 404


def test_delete_removes_row_and_audits(tmp_path):
    app, fd, books = books_app(tmp_path)
    a = admin_client(app)
    r = a.post("/admin/data/books/row/5/delete", data={"admin_password": ADMIN_NEW}, headers=HDR)
    assert r.status_code == 303 and row(fd, books, 5) is None
    assert audit_actions(fd) == [("data_delete", "admin", "books#5")]


def test_create_only_with_editable_and_audits(tmp_path):
    app, fd, books = books_app(tmp_path)
    a = admin_client(app)
    assert a.get("/admin/data/books/new").status_code == 200
    r = a.post("/admin/data/books/new", data={"title": "Fresh", "pages": "12", "in_stock": "true", "secret_note": "no", "id": "7777"},
               headers=HDR)
    assert r.status_code == 303
    new_id = int(r.headers["location"].rsplit("/", 1)[1])
    got = row(fd, books, new_id)
    assert got.title == "Fresh" and got.pages == 12 and got.secret_note is None and new_id != 7777
    assert audit_actions(fd)[0][0] == "data_create"
    bad = a.post("/admin/data/books/new", data={"title": "x", "pages": "zz"}, headers=HDR)
    assert bad.status_code == 422


def test_csrf_still_applies_to_data_writes(tmp_path):
    app, fd, books = books_app(tmp_path)
    a = admin_client(app)
    r = a.post("/admin/data/books/row/1/delete", headers={"Sec-Fetch-Site": "cross-site"})
    assert r.status_code == 403 and row(fd, books, 1) is not None


def test_cell_values_are_escaped(tmp_path):
    app, fd, books = books_app(tmp_path)
    a = admin_client(app)
    with fd.db.engine.begin() as c:
        c.execute(books.update().where(books.c.id == 6).values(title="<script>x</script>", notes="<b>n</b>"))
    for path in ("/admin/data/books?q=script", "/admin/data/books/row/6"):
        t = a.get(path).text
        assert "<script>x" not in t and "<b>n" not in t
    assert "&lt;script&gt;" in a.get("/admin/data/books/row/6").text


def test_database_error_text_is_not_echoed(tmp_path):
    app, fd, books = books_app(tmp_path)
    a = admin_client(app)
    r = a.post("/admin/data/books/row/1", data={"title": "x" * 20, "pages": "9" * 30}, headers=HDR)
    assert r.status_code == 422 and "IntegrityError" not in r.text and "INSERT" not in r.text and "UPDATE" not in r.text


def test_registry_cap(tmp_path, monkeypatch):
    app, fd, books = books_app(tmp_path, register=False)
    monkeypatch.setattr(C, "DATA_MAX_TABLES", 1)
    fd.admin.register("books")
    md = MetaData()
    Table("other", md, Column("id", Integer, primary_key=True))
    md.create_all(fd.db.engine)
    with pytest.raises(ValueError, match="too many"):
        fd.admin.register("other")


def test_default_list_columns_skip_sensitive_names(tmp_path):
    app, fd, books = books_app(tmp_path, register=False)
    fd.admin.register("books")  # no list_columns: the default must not show secret_note
    assert "secret_note" not in fd.admin.tables["books"].list_columns
    assert "secret_note" not in fd.admin.tables["books"].detail_columns
    a = admin_client(app)
    assert "hidden" not in a.get("/admin/data/books").text
    assert "hidden" not in a.get("/admin/data/books/row/1").text


def test_identifier_regexes_refuse_a_trailing_newline(tmp_path):
    from foundation.telemetry import Telemetry
    app, fd, books = books_app(tmp_path, register=False)
    with pytest.raises(ValueError):
        fd.admin.register("books\n")
    with pytest.raises(ValueError):
        Telemetry.validate_event("signup\n", {})


def test_delete_is_off_by_default_and_needs_the_password(tmp_path):
    app, fd, books = books_app(tmp_path, deletable=False)
    a = admin_client(app)
    assert "Delete this row" not in a.get("/admin/data/books/row/1").text
    assert a.post("/admin/data/books/row/1/delete", data={"admin_password": ADMIN_NEW}, headers=HDR).status_code == 404
    assert row(fd, books, 1) is not None


def test_delete_with_wrong_or_missing_password_deletes_nothing(tmp_path):
    app, fd, books = books_app(tmp_path)
    a = admin_client(app)
    assert "Delete this row" in a.get("/admin/data/books/row/1").text
    for data in ({}, {"admin_password": "not-the-password-nope"}):
        assert a.post("/admin/data/books/row/1/delete", data=data, headers=HDR).status_code == 403
    assert row(fd, books, 1) is not None and audit_actions(fd) == []


def test_deletable_must_be_exactly_true(tmp_path):
    app, fd, books = books_app(tmp_path, deletable="yes")
    a = admin_client(app)
    assert a.post("/admin/data/books/row/1/delete", data={"admin_password": ADMIN_NEW}, headers=HDR).status_code == 404


def test_string_primary_keys_with_url_metacharacters_round_trip(tmp_path):
    app, fd = make_app(tmp_path)
    md = MetaData()
    kv = Table("kv", md, Column("k", String(40), primary_key=True), Column("v", String(20)))
    md.create_all(fd.db.engine)
    keys = ["a/b", "q?x=1", "h#frag", "50%25", "plain", "sp ace", "../x"]
    with fd.db.engine.begin() as c:
        c.execute(insert(kv), [{"k": k, "v": "old"} for k in keys])
    fd.admin.register("kv", list_columns=["k", "v"], editable=["v"], deletable=True)
    a = admin_client(app)
    from foundation.databrowser import pk_url
    listing = a.get("/admin/data/kv").text
    for k in keys:
        assert f'href="/admin/data/kv/row/{pk_url(k)}"' in listing
        assert a.get(f"/admin/data/kv/row/{pk_url(k)}").status_code == 200, k
        r = a.post(f"/admin/data/kv/row/{pk_url(k)}", data={"v": "new"}, headers=HDR)
        assert r.status_code == 303 and r.headers["location"] == f"/admin/data/kv/row/{pk_url(k)}"
    with fd.db.engine.connect() as c:
        assert {r.k: r.v for r in c.execute(select(kv))} == {k: "new" for k in keys}
    assert a.post(f"/admin/data/kv/row/{pk_url('a/b')}/delete", data={"admin_password": ADMIN_NEW}, headers=HDR).status_code == 303
    with fd.db.engine.connect() as c:
        assert c.execute(select(kv).where(kv.c.k == "a/b")).first() is None
        assert c.execute(select(kv).where(kv.c.k == "50%25")).first() is not None


def test_deeply_nested_json_is_a_400_not_a_500(tmp_path):
    from sqlalchemy import JSON
    app, fd = make_app(tmp_path)
    md = MetaData()
    docs = Table("docs", md, Column("id", Integer, primary_key=True), Column("body", JSON))
    md.create_all(fd.db.engine)
    with fd.db.engine.begin() as c:
        c.execute(insert(docs).values(id=1))
    fd.admin.register("docs", list_columns=["id"], editable=["body"])
    a = admin_client(app)
    deep = "[" * 5000 + "]" * 5000
    r = a.post("/admin/data/docs/row/1", data={"body": deep}, headers=HDR)
    assert r.status_code == 400 and "nested too deeply" in r.text
    ok = a.post("/admin/data/docs/row/1", data={"body": '{"a": [1, 2]}'}, headers=HDR)
    assert ok.status_code == 303
