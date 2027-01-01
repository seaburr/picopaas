"""Admin-editable platform banner, stored as banner_* rows in platform_settings (defaults in app/config.py).

The text is Markdown; the app renders it, without any HTML in it (frontend/src/utils/markdown.ts). Public read (`GET /api/banner`, it shows on /login); admin read/write under `/admin/banner`.
Reads go through the platform_settings per-database cache, so the public route costs no query on a hit.
"""
import re
import unicodedata
from datetime import datetime, timezone
from typing import Literal, Optional

from fastapi import APIRouter, Depends
from pydantic import BaseModel, ConfigDict, Field, field_validator, model_validator
from sqlalchemy.orm import Session

from app import audit, config, models, platform_settings
from app.db import get_db
from app.dependencies import require_admin_action, require_platform_admin

# Cc control, Cf format (bidi overrides/isolates, zero-width, joiners, BOM), Zl/Zp line/paragraph separators, Cs, Co, Cn
_BAD_CATEGORIES = frozenset({"Cc", "Cf", "Zl", "Zp", "Cs", "Co", "Cn"})
# The app shows links to https:, http:, mailto: and its own pages only, whatever is stored. This is to tell the admin.
_SCRIPT_RE = re.compile(r"(?<![a-z0-9])(?:javascript|vbscript)\s*:|(?<![a-z0-9])data:\S", re.IGNORECASE)
LINK_ERROR = "Links can only go to https://, http:// or mailto: addresses, or to a page here, such as /guide."
# A stored value has at most 255 characters, so the text is kept in parts. banner_title and banner_text are what was
# saved before the text was Markdown.
PARTS = ("banner_md_1", "banner_md_2")
PART = 255


class BannerOut(BaseModel):
    enabled: bool
    level: Literal["info", "warning"]
    text: str  # Markdown
    abuse_contact: str = ""  # public: the address on the legal page; "" = none published (not part of the banner PUT)
    snow: bool = False  # public: holiday snow is on today (setting on and inside the UTC window); read-only


class BannerIn(BaseModel):
    model_config = ConfigDict(extra="forbid")
    enabled: bool
    level: Literal["info", "warning"]
    text: str = Field(max_length=config.BANNER_TEXT_MAX)
    abuse_contact: Optional[str] = Field(default=None, exclude=True)  # read-only echo from GET; ignored (set it under Settings)
    snow: Optional[bool] = Field(default=None, exclude=True)  # read-only echo from GET; ignored

    @field_validator("text")
    @classmethod
    def _clean(cls, v: str) -> str:
        v = v.replace("\r\n", "\n").strip()
        if any(unicodedata.category(c) in _BAD_CATEGORIES for c in v if c != "\n"):
            raise ValueError("can't contain control or invisible formatting characters")
        if _SCRIPT_RE.search(v):
            raise ValueError(LINK_ERROR)
        return v

    @model_validator(mode="after")
    def _text_when_enabled(self):
        if self.enabled and not self.text:
            raise ValueError("text can't be empty while the banner is enabled")
        return self


def _text(raw: dict[str, str]) -> str:
    if PARTS[0] in raw:
        return "".join(raw.get(k, "") for k in PARTS)
    text = raw.get("banner_text", config.BANNER_TEXT)
    return f"**{raw['banner_title']}** {text}".strip() if raw.get("banner_title") else text


def current(db: Session) -> BannerOut:
    raw = platform_settings._overrides(db)
    level = raw.get("banner_level", config.BANNER_LEVEL)
    return BannerOut(
        enabled=raw["banner_enabled"] == "1" if "banner_enabled" in raw else config.BANNER_ENABLED,
        level=level if level in config.BANNER_LEVELS else config.BANNER_LEVEL,
        text=_text(raw),
        abuse_contact=platform_settings.abuse_contact(db),
        snow=platform_settings.snow_active(db),
    )


public_router = APIRouter(tags=["banner"])
admin_router = APIRouter(prefix="/admin", tags=["admin"], dependencies=[Depends(require_platform_admin)])


@public_router.get("/api/banner", response_model=BannerOut)
def get_public_banner(db: Session = Depends(get_db)):
    return current(db)


@admin_router.get("/banner", response_model=BannerOut)
def get_admin_banner(db: Session = Depends(get_db)):
    return current(db)


@admin_router.put("/banner", response_model=BannerOut)
def put_banner(payload: BannerIn, db: Session = Depends(get_db),
               admin: models.User = Depends(require_admin_action)):
    before = current(db)
    now = datetime.now(timezone.utc).replace(tzinfo=None)
    values = {"banner_enabled": "1" if payload.enabled else "0", "banner_level": payload.level,
              **{k: payload.text[n * PART:(n + 1) * PART] for n, k in enumerate(PARTS)}}
    rows = {r.key: r for r in db.query(models.PlatformSetting).filter(models.PlatformSetting.key.in_(tuple(values))).all()}
    for k, v in values.items():
        if k in rows:
            rows[k].value, rows[k].updated_at, rows[k].updated_by = v, now, admin.email
        else:
            db.add(models.PlatformSetting(key=k, value=v, updated_at=now, updated_by=admin.email))
    db.commit()
    platform_settings.invalidate()
    after = current(db)
    audit.record(db, admin, "banner.update", "setting", "banner",
                 f"enabled {before.enabled} -> {after.enabled}; level {before.level} -> {after.level}; "
                 f"text {'changed' if before.text != after.text else 'unchanged'}")
    return after
