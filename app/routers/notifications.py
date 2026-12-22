"""Per-app outbound notification channels (Slack, Discord, signed generic webhook). See app/notifications.py.

The URL is write-only: it is encrypted on save and never returned; responses carry only the host. A generic webhook's
signing secret is returned exactly once, in the create response."""
from datetime import datetime
from typing import List, Optional

from fastapi import APIRouter, Depends, HTTPException
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import select
from sqlalchemy.orm import Session

from app import audit, config, crypto, models, notifications, projects, ratelimit
from app.db import get_db
from app.db_locking import locked_read
from app.dependencies import get_active_user, get_notifier, get_notify_resolver
from app.providers.base import Notifier

router = APIRouter(prefix="/apps/{app_id}/notifications", tags=["notifications"])

Kind = str


class ChannelCreate(BaseModel):
    model_config = ConfigDict(extra="forbid")
    kind: str = Field(pattern="^(slack|discord|webhook)$")
    name: str = Field(min_length=1, max_length=config.NOTIFY_NAME_MAX_CHARS)
    url: str = Field(min_length=1, max_length=config.NOTIFY_URL_MAX_CHARS)
    events: List[str] = Field(min_length=1)
    enabled: bool = True


class ChannelUpdate(BaseModel):
    model_config = ConfigDict(extra="forbid")
    name: Optional[str] = Field(default=None, min_length=1, max_length=config.NOTIFY_NAME_MAX_CHARS)
    url: Optional[str] = Field(default=None, min_length=1, max_length=config.NOTIFY_URL_MAX_CHARS)
    events: Optional[List[str]] = Field(default=None, min_length=1)
    enabled: Optional[bool] = None


class ChannelOut(BaseModel):
    id: int
    kind: str
    name: str
    url_masked: str
    events: List[str]
    enabled: bool
    last_status: Optional[str] = None
    last_error: Optional[str] = None
    last_attempt_at: Optional[datetime] = None
    last_success_at: Optional[datetime] = None
    created_at: datetime
    signing_secret: Optional[str] = None  # webhook only, create response only


class ChannelList(BaseModel):
    channels: List[ChannelOut]
    events: dict  # event key -> title
    max_channels: int


class TestOut(BaseModel):
    status: str  # sent | failed
    error: Optional[str] = None


def _out(ch: models.NotificationChannel, secret: Optional[str] = None) -> ChannelOut:
    return ChannelOut(id=ch.id, kind=ch.kind, name=ch.name, url_masked=notifications.masked_url(ch),
                      events=list(ch.events or []), enabled=ch.enabled, last_status=ch.last_status,
                      last_error=ch.last_error, last_attempt_at=ch.last_attempt_at,
                      last_success_at=ch.last_success_at, created_at=ch.created_at, signing_secret=secret)


def _app(db: Session, app_id: int, user: models.User, *, write: bool = False) -> models.App:
    app = projects.get_app_for_member(db, app_id, user, allow_admin=True, detail="App not found.")
    if write and app.status == "suspended":
        raise HTTPException(status_code=409, detail="This app is suspended, so its notifications can't be changed.")
    return app


def _channel(db: Session, app: models.App, channel_id: int) -> models.NotificationChannel:
    ch = db.query(models.NotificationChannel).filter(models.NotificationChannel.id == channel_id,
                                                     models.NotificationChannel.app_id == app.id).first()
    if ch is None:
        raise HTTPException(status_code=404, detail="Notification channel not found.")
    return ch


def _check_events(events: List[str]) -> List[str]:
    bad = [e for e in events if e not in notifications.EVENT_TITLES]
    if bad:
        raise HTTPException(status_code=422, detail=f"Unknown event: {bad[0][:40]}")
    return sorted(set(events), key=notifications.EVENTS.index)


def _check_url(kind: str, url: str, resolve) -> str:
    try:
        return notifications.validate_url(kind, url.strip(), resolve)
    except ValueError as exc:
        raise HTTPException(status_code=422, detail=str(exc)) from None


@router.get("", response_model=ChannelList)
def list_channels(app_id: int, db: Session = Depends(get_db), user: models.User = Depends(get_active_user)):
    app = _app(db, app_id, user)
    rows = (db.query(models.NotificationChannel).filter(models.NotificationChannel.app_id == app.id)
            .order_by(models.NotificationChannel.id).all())
    return ChannelList(channels=[_out(c) for c in rows], events=notifications.EVENT_TITLES,
                       max_channels=config.NOTIFY_MAX_CHANNELS_PER_APP)


@router.post("", response_model=ChannelOut, status_code=201)
def create_channel(app_id: int, payload: ChannelCreate, db: Session = Depends(get_db),
                   user: models.User = Depends(get_active_user), resolve=Depends(get_notify_resolver)):
    app = _app(db, app_id, user, write=True)
    events = _check_events(payload.events)
    url = payload.url.strip()
    host = _check_url(payload.kind, url, resolve)
    aid, uid = app.id, user.id
    # K231: serialize creations per app; the channel rows are read with locking reads, so two requests can't both pass the cap.
    db.execute(locked_read(select(models.App.id).where(models.App.id == aid).with_for_update(),
                           "serializes channel creation per app"))
    count = len(db.execute(locked_read(
        select(models.NotificationChannel.id).where(models.NotificationChannel.app_id == aid).with_for_update(),
        "the cap check IS this locked read")).scalars().all())
    if count >= config.NOTIFY_MAX_CHANNELS_PER_APP:
        raise HTTPException(status_code=409, detail=(
            f"This app already has {count} notification channels, the most allowed. Delete one first."))
    secret = notifications.new_signing_secret() if payload.kind == "webhook" else None
    ch = models.NotificationChannel(
        app_id=aid, kind=payload.kind, name=payload.name.strip(), url_encrypted=crypto.encrypt(url), url_host=host,
        secret_encrypted=crypto.encrypt(secret) if secret else None, events=events, enabled=payload.enabled,
        created_by=uid)
    db.add(ch)
    db.commit()
    db.refresh(ch)
    audit.record(db, user, "notification.create", "app", app.id, f"channel={ch.id} kind={ch.kind} host={host}")
    return _out(ch, secret)


@router.patch("/{channel_id}", response_model=ChannelOut)
def update_channel(app_id: int, channel_id: int, payload: ChannelUpdate, db: Session = Depends(get_db),
                   user: models.User = Depends(get_active_user), resolve=Depends(get_notify_resolver)):
    app = _app(db, app_id, user, write=True)
    ch = _channel(db, app, channel_id)
    if payload.events is not None:
        ch.events = _check_events(payload.events)
    if payload.name is not None:
        ch.name = payload.name.strip()
    if payload.enabled is not None:
        ch.enabled = payload.enabled
    if payload.url is not None:
        url = payload.url.strip()
        ch.url_host = _check_url(ch.kind, url, resolve)
        ch.url_encrypted = crypto.encrypt(url)
    db.commit()
    db.refresh(ch)
    audit.record(db, user, "notification.update", "app", app.id, f"channel={ch.id} host={ch.url_host}")
    return _out(ch)


@router.delete("/{channel_id}", status_code=204)
def delete_channel(app_id: int, channel_id: int, db: Session = Depends(get_db),
                   user: models.User = Depends(get_active_user)):
    app = _app(db, app_id, user)
    ch = _channel(db, app, channel_id)
    db.query(models.NotificationOutbox).filter(models.NotificationOutbox.channel_id == ch.id).delete(
        synchronize_session=False)
    db.delete(ch)
    db.commit()
    audit.record(db, user, "notification.delete", "app", app.id, f"channel={channel_id}")


@router.post("/{channel_id}/test", response_model=TestOut)
def test_channel(app_id: int, channel_id: int, db: Session = Depends(get_db),
                 user: models.User = Depends(get_active_user), notifier: Notifier = Depends(get_notifier),
                 resolve=Depends(get_notify_resolver)):
    app = _app(db, app_id, user, write=True)
    ch = _channel(db, app, channel_id)
    ratelimit.check_notify_test(db, user.id)
    row = notifications.send_test(db, ch, notifier, resolve)
    return TestOut(status=row.status, error=row.last_error)
