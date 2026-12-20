"""A tiny HTML builder. Every value goes through html.escape unless it is already Safe, so there is no raw interpolation."""
from __future__ import annotations

import html
from typing import Callable

CSP = "default-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'"


class Safe(str):
    """Marks markup that is already escaped (only produced by this module)."""


def e(value: object) -> Safe:
    if isinstance(value, Safe):
        return value
    return Safe(html.escape(str(value), quote=True))


def tag(name: str, /, *children: object, **attrs: object) -> Safe:
    parts = []
    for k, v in attrs.items():
        k = k.rstrip("_").replace("_", "-")
        if v is True:
            parts.append(f" {k}")
        elif v not in (False, None):
            parts.append(f' {k}="{e(v)}"')
    if name in ("input", "meta", "link", "br", "hr"):
        return Safe(f"<{name}{''.join(parts)}>")
    return Safe(f"<{name}{''.join(parts)}>{''.join(e(c) for c in children)}</{name}>")


def form(action: str, *children: object, method: str = "post", **attrs: object) -> Safe:
    return tag("form", *children, action=action, method=method, **attrs)


def field(label: str, name: str, type_: str = "text", value: object = "", **attrs: object) -> Safe:
    return tag("label", label, tag("input", type=type_, name=name, value=value or None, **attrs))


def button(label: str, **attrs: object) -> Safe:
    return tag("button", label, type="submit", **attrs)


def select_(label: str, name: str, options: list[str], selected: str = "") -> Safe:
    return tag("label", label, tag("select", *[tag("option", o, value=o, selected=(o == selected)) for o in options], name=name))


def table(headers: list[str], rows: list[list[object]]) -> Safe:
    head = tag("tr", *[tag("th", h) for h in headers])
    body = [tag("tr", *[tag("td", c) for c in r]) for r in rows]
    return tag("div", tag("table", tag("thead", head), tag("tbody", *body)), class_="fd-scroll")


Layout = Callable[[str, Safe, "list[tuple[str, str]] | None"], Safe]


def default_layout(title: str, body: Safe, nav: "list[tuple[str, str]] | None" = None) -> Safe:
    navbar = tag("nav", *[tag("a", label, href=href) for label, href in nav]) if nav else ""
    return Safe(
        "<!doctype html>"
        + tag("html", tag("head",
                          tag("meta", charset="utf-8"),
                          tag("meta", name="viewport", content="width=device-width, initial-scale=1"),
                          tag("title", title),
                          tag("link", rel="stylesheet", href="/__foundation/style.css")),
              tag("body", navbar, tag("main", tag("h1", title), body)), lang="en"))


STYLE = """
:root{--fd-bg:#fff;--fd-fg:#1b1f24;--fd-muted:#5b6570;--fd-accent:#1a56db;--fd-border:#d5dae0;--fd-danger:#b42318;--fd-radius:6px}
*{box-sizing:border-box}body{margin:0;background:var(--fd-bg);color:var(--fd-fg);font:16px/1.5 system-ui,sans-serif}
nav{display:flex;flex-wrap:wrap;gap:1rem;padding:.75rem 1rem;border-bottom:1px solid var(--fd-border)}
a{color:var(--fd-accent)}main{max-width:56rem;margin:0 auto;padding:1rem}
label{display:block;margin:.75rem 0;font-weight:600}
input,select{display:block;width:100%;max-width:26rem;margin-top:.25rem;padding:.5rem;border:1px solid var(--fd-border);border-radius:var(--fd-radius);font:inherit}
button{padding:.5rem 1rem;border:0;border-radius:var(--fd-radius);background:var(--fd-accent);color:#fff;font:inherit;cursor:pointer}
button.danger{background:var(--fd-danger)}
.fd-error{color:var(--fd-danger)}.fd-muted{color:var(--fd-muted)}.fd-scroll{overflow-x:auto}
table{border-collapse:collapse;width:100%}th,td{text-align:left;padding:.4rem .6rem;border-bottom:1px solid var(--fd-border);white-space:nowrap}
code{word-break:break-all}
"""
