"""Admin data browser: list, search, detail, edit, delete (and create) for the tables the app registers.

Table and column names come ONLY from `fd.admin.register(...)` (checked against the reflected table), never from a
request; `fd_` tables are refused by name; `editable` is the allow-list of columns a form may write.
"""
from __future__ import annotations

import base64
import datetime as dt
import decimal
import json
from typing import Any

from fastapi import APIRouter, HTTPException, Request
from sqlalchemy import Table, delete, insert, or_, select, update
from sqlalchemy import types as T
from sqlalchemy.exc import SQLAlchemyError
from starlette.responses import RedirectResponse, Response

from . import config as C
from .auth import endpoint, require_role
from .pages import Safe, button, field, form, select_, table, tag
from .util import client_addr

require_admin = require_role("admin")


class FormError(Exception):
    def __init__(self, message: str, status: int = 422):
        super().__init__(message)
        self.status = status


def pk_url(value: Any) -> str:
    """A primary key as one URL segment: integers as is, anything else as unpadded base64url of its UTF-8 text, so '/',
    '?', '#' and '%' in a key can't change routing (servers and test clients decode percent escapes a varying number of times)."""
    if isinstance(value, int) and not isinstance(value, bool):
        return str(value)
    return base64.urlsafe_b64encode(str(value).encode("utf-8")).decode("ascii").rstrip("=")


def pk_parse(raw: str) -> str:
    try:
        return base64.urlsafe_b64decode(raw + "=" * (-len(raw) % 4)).decode("utf-8")
    except (ValueError, UnicodeDecodeError):
        raise HTTPException(status_code=404) from None


def kind_of(col) -> str | None:
    t = col.type
    if isinstance(t, T.Boolean):
        return "bool"
    if isinstance(t, T.Integer):
        return "int"
    if isinstance(t, T.Numeric):  # Float is a Numeric
        return "number"
    if isinstance(t, T.DateTime):
        return "datetime"
    if isinstance(t, T.Date):
        return "date"
    if isinstance(t, T.Enum):
        return "enum"
    if isinstance(t, T.JSON):
        return "json"
    if isinstance(t, T.Text):
        return "text"
    if isinstance(t, T.String):
        return "string"
    if isinstance(t, T.LargeBinary):
        return "binary"
    return None


class Registered:
    def __init__(self, name: str, tbl: Table, list_columns, search, editable, readonly, deletable: bool = False):
        self.name = name
        self.table = tbl
        cols = {c.name: c for c in tbl.columns}
        pk = list(tbl.primary_key.columns)
        if len(pk) != 1:
            raise ValueError(f"{name}: the data browser needs a single-column primary key")
        self.pk = pk[0]
        if list_columns is None:
            list_columns = [c.name for c in tbl.columns if kind_of(c) not in ("binary", "json")
                            and not C.DATA_SENSITIVE_COLUMN_RE.search(c.name)][:6]  # sensitive-looking names need naming
        self.list_columns = self._names(cols, list_columns, "list_columns")
        self.search = self._names(cols, search or [], "search")
        self.editable = self._names(cols, editable or [], "editable")
        self.readonly = self._names(cols, readonly or [], "readonly")
        for n in self.search:
            if kind_of(cols[n]) not in ("string", "text", "int"):
                raise ValueError(f"{name}.{n}: search works on text and integer columns")
        for n in self.editable:
            if kind_of(cols[n]) in (None, "binary"):
                raise ValueError(f"{name}.{n}: this column type can't be edited here")
        if set(self.editable) & set(self.readonly):
            raise ValueError(f"{name}: a column can't be both editable and readonly")
        self.creatable = bool(self.editable)
        self.deletable = deletable is True
        seen = set(self.list_columns) | set(self.editable) | set(self.readonly) | {self.pk.name}
        self.detail_columns = [c.name for c in tbl.columns if c.name in seen]  # table order; unnamed columns stay hidden

    @staticmethod
    def _names(cols, names, what: str) -> list[str]:
        if not isinstance(names, (list, tuple)) or not all(isinstance(n, str) for n in names):
            raise ValueError(f"{what} must be a list of column names")
        for n in names:
            if n not in cols:
                raise ValueError(f"{what}: unknown column {n!r}")
        return list(dict.fromkeys(names))

    def col(self, name: str):
        return self.table.c[name]


class DataBrowser:
    """fd.admin: register(table, list_columns=..., search=..., editable=..., readonly=...)."""

    def __init__(self, fd):
        self.fd = fd
        self.tables: dict[str, Registered] = {}

    def register(self, table_name, *, list_columns=None, search=None, editable=None, readonly=None, deletable: bool = False) -> None:
        name = table_name.name if isinstance(table_name, Table) else table_name
        if not isinstance(name, str) or not C.DATA_TABLE_NAME_RE.match(name):
            raise ValueError("table name must be a plain identifier")
        if name.lower().startswith(C.DATA_RESERVED_PREFIX):
            raise ValueError(f"table names starting with {C.DATA_RESERVED_PREFIX!r} belong to the foundation")
        if name in self.tables:
            raise ValueError(f"{name} is already registered")
        if len(self.tables) >= C.DATA_MAX_TABLES:
            raise ValueError("too many registered tables")
        tbl = table_name if isinstance(table_name, Table) else self.fd.db.table(name)
        self.tables[name] = Registered(name, tbl, list_columns, search, editable, readonly, deletable)


def _cell(value: Any, kind: str | None, cap: int) -> str:
    if value is None:
        return ""
    if isinstance(value, (bytes, bytearray, memoryview)):
        return "(binary)"
    if isinstance(value, (dict, list)):
        value = json.dumps(value, default=str)
    text = str(value)
    return text if len(text) <= cap else text[:cap] + "..."


def parse_value(col, kind: str, raw: str):
    """One form value to a Python value for the column; FormError with a short reason."""
    nullable = bool(col.nullable)
    if raw == "" and kind not in ("string", "text"):
        if nullable:
            return None
        raise FormError(f"{col.name} is required")
    if raw == "" and nullable:
        return None
    limit = C.DATA_TEXT_INPUT_CHARS
    length = getattr(col.type, "length", None)
    try:
        if kind == "string":
            if len(raw) > (length or limit):
                raise FormError(f"{col.name} is too long")
            return raw
        if kind == "text":
            if len(raw) > limit:
                raise FormError(f"{col.name} is too long")
            return raw
        if kind == "int":
            v = int(raw)
            if abs(v) >= 2 ** 63:
                raise FormError(f"{col.name} is out of range")
            return v
        if kind == "number":
            d = decimal.Decimal(raw)
            if not d.is_finite():
                raise FormError(f"{col.name} must be a number")
            return d if isinstance(col.type, T.Numeric) and not isinstance(col.type, T.Float) else float(d)
        if kind == "bool":
            if raw not in ("true", "false"):
                raise FormError(f"{col.name} must be true or false")
            return raw == "true"
        if kind == "date":
            return dt.date.fromisoformat(raw)
        if kind == "datetime":
            return dt.datetime.fromisoformat(raw)
        if kind == "enum":
            if raw not in list(col.type.enums):
                raise FormError(f"{col.name} is not one of the allowed values")
            return raw
        if kind == "json":
            if len(raw) > limit:
                raise FormError(f"{col.name} is too long")
            value = json.loads(raw)
            stack = [(value, 1)]
            while stack:  # iterative, so a deep value can't recurse here either
                item, depth = stack.pop()
                if isinstance(item, (dict, list)):
                    if depth > C.DATA_JSON_MAX_DEPTH:
                        raise FormError(f"{col.name} is nested too deeply", 400)
                    stack.extend((x, depth + 1) for x in (item.values() if isinstance(item, dict) else item))
            return value
    except FormError:
        raise
    except RecursionError:
        raise FormError(f"{col.name} is nested too deeply", 400) from None
    except (ValueError, decimal.InvalidOperation, ArithmeticError):
        raise FormError(f"{col.name} isn't a valid {kind}") from None
    raise FormError(f"{col.name} can't be edited here")


def _input(col, kind: str, value: Any = None) -> Safe:
    label = col.name
    shown = "" if value is None else (json.dumps(value) if kind == "json" else str(value))
    if kind == "bool":
        cur = "" if value is None else ("true" if value else "false")
        opts = (["", "true", "false"] if col.nullable else ["true", "false"])
        return select_(label, col.name, opts, cur)
    if kind == "enum":
        return select_(label, col.name, ([""] if col.nullable else []) + list(col.type.enums), shown)
    if kind in ("text", "json"):
        return tag("label", label, tag("textarea", shown, name=col.name, maxlength=C.DATA_TEXT_INPUT_CHARS))
    kw: dict[str, Any] = {}
    itype = "text"
    if kind == "int":
        itype, kw = "number", {"step": "1"}
    elif kind == "number":
        itype, kw = "number", {"step": "any"}
    elif kind == "date":
        itype = "date"
    elif kind == "datetime":
        itype, kw = "datetime-local", {"step": "1"}
        shown = shown.replace(" ", "T")
    elif kind == "string" and getattr(col.type, "length", None):
        kw = {"maxlength": col.type.length}
    return field(label, col.name, itype, shown, **kw)


def build_router(fd) -> APIRouter:
    r = APIRouter(prefix="/admin/data")
    tp = fd.cfg.trusted_proxies

    def page(title: str, body: object, status: int = 200) -> Response:
        return fd.page(title, body if isinstance(body, Safe) else tag("div", body), status=status, nav=fd.portal_nav(),
                       no_referrer=True)

    def reg(request: Request) -> Registered:
        entry = fd.admin.tables.get(request.path_params["t"])  # lookup by registered name only
        if entry is None:
            raise HTTPException(status_code=404)
        return entry

    def pk_of(entry: Registered, request: Request):
        raw = request.path_params["pk"]
        if kind_of(entry.pk) != "int":
            return pk_parse(raw)
        try:
            return int(raw)
        except ValueError:
            raise HTTPException(status_code=404) from None

    def fetch(entry: Registered, pk):
        cols = [entry.col(n) for n in entry.detail_columns]
        with fd.db.engine.connect() as conn:
            row = conn.execute(select(*cols).where(entry.pk == pk)).first()
        if row is None:
            raise HTTPException(status_code=404)
        return row

    def audit(action: str, me, entry: Registered, pk, cols: list[str], request: Request) -> None:
        target = f"{entry.name}#{str(pk)[:20]}"
        if cols:
            target += ":" + ",".join(cols)
        fd.audit.record(action, actor=me.username, target=target[:C.AUDIT_TARGET_CHARS], addr=client_addr(request, tp))

    def err(msg: str, back: str, status: int = 422) -> Response:
        return page("Not saved", tag("div", tag("p", msg, class_="fd-error"), tag("a", "Back", href=back)), status)

    # list ----------------------------------------------------------------------------------------
    def index(request: Request):
        require_admin(request)
        rows = [[tag("a", n, href=f"/admin/data/{n}"), len(e.list_columns), "yes" if e.creatable else "no"]
                for n, e in fd.admin.tables.items()]
        return page("Data", tag("div", table(["Table", "Columns shown", "Editable"], rows) if rows else
                                tag("p", "No tables are registered. The app registers them with fd.admin.register(...).",
                                    class_="fd-muted")))

    def listing(request: Request):
        require_admin(request)
        e = reg(request)
        q = request.query_params.get("q", "")[:C.DATA_MAX_SEARCH_CHARS].strip()
        try:
            pg = max(0, min(int(request.query_params.get("page", "0")), 100_000))
        except ValueError:
            pg = 0
        cols = [e.col(n) for n in e.list_columns]
        stmt = select(*cols, e.pk.label("__pk")).order_by(e.pk)
        if q and e.search:
            conds = []
            for n in e.search:
                c = e.col(n)
                if kind_of(c) == "int":
                    if q.lstrip("-").isdigit() and len(q) < 19:
                        conds.append(c == int(q))
                else:
                    conds.append(c.contains(q, autoescape=True))
            stmt = stmt.where(or_(*conds)) if conds else stmt.where(False)
        with fd.db.engine.connect() as conn:
            rows = list(conn.execute(stmt.offset(pg * C.DATA_PAGE_SIZE).limit(C.DATA_PAGE_SIZE)))
        head = [*e.list_columns]
        body = []
        for row in rows:
            cells: list[object] = [_cell(row[i], kind_of(c), C.DATA_CELL_CHARS) for i, c in enumerate(cols)]
            cells[0] = tag("a", cells[0] or "(empty)", href=f"/admin/data/{e.name}/row/{pk_url(row[-1])}")
            body.append(cells)
        qs = f"q={q}&" if q else ""
        more = tag("p", tag("a", "Next page", href=f"/admin/data/{e.name}?{qs}page={pg + 1}")) if len(rows) == C.DATA_PAGE_SIZE else ""
        search = form(f"/admin/data/{e.name}", field("Search", "q", value=q), button("Search"), method="get") if e.search else ""
        new = tag("p", tag("a", "New row", href=f"/admin/data/{e.name}/new")) if e.creatable else ""
        return page(e.name, tag("div", search, new, table(head, body), more))

    # detail and edit -----------------------------------------------------------------------------
    def detail(request: Request, error: str = "", status: int = 200, values: dict | None = None):
        require_admin(request)
        e = reg(request)
        pk = pk_of(e, request)
        row = fetch(e, pk)
        shown = [[n, _cell(row[i], kind_of(e.col(n)), C.DATA_VALUE_CHARS)] for i, n in enumerate(e.detail_columns)]
        parts: list[object] = [tag("p", tag("a", "Back to list", href=f"/admin/data/{e.name}")), table(["Column", "Value"], shown)]
        if e.editable:
            fields = []
            for n in e.editable:
                if n == e.pk.name:
                    continue
                c = e.col(n)
                cur = (values or {}).get(n, row[e.detail_columns.index(n)] if n in e.detail_columns else None)
                fields.append(_input(c, kind_of(c), cur))
            if error:
                parts.append(tag("p", error, class_="fd-error"))
            if fields:
                parts += [tag("h2", "Edit"), form(f"/admin/data/{e.name}/row/{pk_url(pk)}", *fields, button("Save"))]
        if e.deletable:
            parts += [tag("h2", "Delete"), form(f"/admin/data/{e.name}/row/{pk_url(pk)}/delete",
                                                  tag("p", "Deleting a row can't be undone.", class_="fd-muted"),
                                                  field("Your password (to confirm)", "admin_password", "password",
                                                        autocomplete="current-password", required=True),
                                                  button("Delete this row", class_="danger"))]
        return page(f"{e.name} {pk}", tag("div", *parts), status)

    def edit(request: Request, data: dict[str, str]):
        me = require_admin(request)
        e = reg(request)
        pk = pk_of(e, request)
        fetch(e, pk)
        changes: dict[str, Any] = {}
        try:
            for n in e.editable:  # allow-list: other form keys are ignored, the primary key is never updated
                if n == e.pk.name or n not in data:
                    continue
                c = e.col(n)
                changes[n] = parse_value(c, kind_of(c), data[n])
        except FormError as ex:
            return detail(request, str(ex), ex.status, data)
        if not changes:
            return RedirectResponse(f"/admin/data/{e.name}/row/{pk_url(pk)}", status_code=303)
        try:
            with fd.db.engine.begin() as conn:
                conn.execute(update(e.table).where(e.pk == pk).values(**changes))
        except SQLAlchemyError:  # the driver's text can hold values: say only that it was refused
            return detail(request, "The database refused this change.", 409, data)
        audit("data_edit", me, e, pk, sorted(changes), request)
        return RedirectResponse(f"/admin/data/{e.name}/row/{pk_url(pk)}", status_code=303)

    def remove(request: Request, data: dict[str, str]):
        me = require_admin(request)
        e = reg(request)
        if not e.deletable:
            raise HTTPException(status_code=404)
        pk = pk_of(e, request)
        fetch(e, pk)
        if not fd.auth.stepup_ok(me, str(data.get("admin_password", "")), client_addr(request, tp)):
            return err("Your password is wrong.", f"/admin/data/{e.name}/row/{pk_url(pk)}", 403)
        try:
            with fd.db.engine.begin() as conn:
                conn.execute(delete(e.table).where(e.pk == pk))
        except SQLAlchemyError:
            return err("The database refused this delete.", f"/admin/data/{e.name}/row/{pk_url(pk)}", 409)
        audit("data_delete", me, e, pk, [], request)
        return RedirectResponse(f"/admin/data/{e.name}", status_code=303)

    # create (only when `editable` was given) -----------------------------------------------------
    def new_form(request: Request, error: str = "", values: dict | None = None, status: int = 200):
        require_admin(request)
        e = reg(request)
        if not e.creatable:
            raise HTTPException(status_code=404)
        fields = [_input(e.col(n), kind_of(e.col(n)), (values or {}).get(n)) for n in e.editable]
        parts: list[object] = [tag("p", tag("a", "Back to list", href=f"/admin/data/{e.name}"))]
        if error:
            parts.append(tag("p", error, class_="fd-error"))
        parts.append(form(f"/admin/data/{e.name}/new", *fields, button("Create")))
        return page(f"New {e.name} row", tag("div", *parts), status)

    def create(request: Request, data: dict[str, str]):
        me = require_admin(request)
        e = reg(request)
        if not e.creatable:
            raise HTTPException(status_code=404)
        values: dict[str, Any] = {}
        try:
            for n in e.editable:
                c = e.col(n)
                raw = data.get(n, "")
                if raw == "" and (c.default is not None or c.server_default is not None or c.autoincrement is True
                                  or (c is e.pk and kind_of(c) == "int")):
                    continue  # let the database fill it
                values[n] = parse_value(c, kind_of(c), raw)
        except FormError as ex:
            return new_form(request, str(ex), data, ex.status)
        try:
            with fd.db.engine.begin() as conn:
                res = conn.execute(insert(e.table).values(**values))
                new_pk = values.get(e.pk.name) if e.pk.name in values else (res.inserted_primary_key[0] if res.inserted_primary_key else None)
        except SQLAlchemyError:
            return new_form(request, "The database refused this row.", data, 409)
        audit("data_create", me, e, new_pk, sorted(values), request)
        if new_pk is None:
            return RedirectResponse(f"/admin/data/{e.name}", status_code=303)
        return RedirectResponse(f"/admin/data/{e.name}/row/{pk_url(new_pk)}", status_code=303)

    r.add_api_route("", endpoint(index), methods=["GET"], include_in_schema=False)
    r.add_api_route("/{t}", endpoint(listing), methods=["GET"], include_in_schema=False)
    r.add_api_route("/{t}/new", endpoint(new_form), methods=["GET"], include_in_schema=False)
    r.add_api_route("/{t}/new", endpoint(create, True), methods=["POST"], include_in_schema=False)
    r.add_api_route("/{t}/row/{pk}", endpoint(detail), methods=["GET"], include_in_schema=False)
    r.add_api_route("/{t}/row/{pk}", endpoint(edit, True), methods=["POST"], include_in_schema=False)
    r.add_api_route("/{t}/row/{pk}/delete", endpoint(remove, True), methods=["POST"], include_in_schema=False)
    return r

