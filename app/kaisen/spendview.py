"""Project spend view: windowed totals, per-build breakdown, per-member split and a daily series.

Every metered Anthropic call is a KaisenEvent (run events carry build_id; Improve brief presses have none until a
build claims them). All numbers come from grouped queries on that one table, so the cost does not grow with builds."""
from datetime import datetime, timedelta, timezone

from sqlalchemy import case, distinct, func, select
from sqlalchemy.orm import Session

from app import config, models
from .models import KaisenBuild, KaisenEvent


def _now() -> datetime:
    return datetime.now(timezone.utc).replace(tzinfo=None)


def _usd(v) -> float:
    return round(float(v or 0.0), 2)


def _iso(v):
    return v.isoformat() if v is not None else None


def view(s: Session, project_id: int, viewer_id: int, is_owner: bool, window: str) -> dict:
    now = _now()
    ev = KaisenEvent
    base = ev.project_id == project_id
    sums = [func.coalesce(func.sum(case((ev.at >= now - timedelta(days=d), ev.usd), else_=0.0)), 0.0)
            for d in config.KAISEN_SPEND_WINDOWS.values()]
    totals = dict(zip(config.KAISEN_SPEND_WINDOWS, s.execute(select(*sums).where(base)).one()))
    since = now - timedelta(days=config.KAISEN_SPEND_WINDOWS[window])
    win = (base, ev.at >= since)

    brows = s.execute(
        select(ev.build_id, func.sum(ev.usd), func.count(distinct(ev.run_id)), func.max(ev.at),
               KaisenBuild.name, KaisenBuild.deleted_at, models.App.id, models.App.name, models.App.deleted_at)
        .select_from(ev).outerjoin(KaisenBuild, KaisenBuild.id == ev.build_id)
        .outerjoin(models.App, models.App.id == KaisenBuild.app_id)
        .where(*win, ev.build_id.is_not(None)).group_by(ev.build_id, KaisenBuild.name, KaisenBuild.deleted_at,
                                                        models.App.id, models.App.name, models.App.deleted_at)
        .order_by(func.sum(ev.usd).desc(), ev.build_id)).all()
    builds = []
    for bid, usd, runs, last, bname, bdel, aid, aname, adel in brows:
        gone = aid is None or adel is not None
        builds.append({"build_id": bid, "build_title": bname or "(deleted build)", "build_deleted": bname is None or bdel is not None,
                       "app_id": None if gone else aid, "app_name": None if gone else aname,
                       "usd": _usd(usd), "runs": runs, "last_run_at": _iso(last)})

    other = s.execute(select(func.coalesce(func.sum(ev.usd), 0.0), func.count(ev.id), func.max(ev.at))
                      .where(*win, ev.build_id.is_(None))).one()

    mq = (select(ev.user_id, func.sum(ev.usd), models.User.email).select_from(ev)
          .outerjoin(models.User, models.User.id == ev.user_id).where(*win)
          .group_by(ev.user_id, models.User.email).order_by(func.sum(ev.usd).desc()))
    if not is_owner:
        mq = mq.where(ev.user_id == viewer_id)
    members = [{"user_id": uid, "email": email, "usd": _usd(usd)} for uid, usd, email in s.execute(mq)]

    day = func.date(ev.at)
    start = (now - timedelta(days=config.KAISEN_SPEND_SERIES_DAYS - 1)).replace(hour=0, minute=0, second=0, microsecond=0)
    per_day = {str(d): usd for d, usd in s.execute(
        select(day, func.sum(ev.usd)).where(base, ev.at >= start).group_by(day))}
    daily = []
    for i in range(config.KAISEN_SPEND_SERIES_DAYS):
        d = (start + timedelta(days=i)).date().isoformat()
        daily.append({"date": d, "usd": _usd(per_day.get(d))})

    return {"project_id": project_id, "window": window, "totals": {k: _usd(v) for k, v in totals.items()},
            "builds": builds,
            "project_level": {"usd": _usd(other[0]), "calls": other[1], "last_at": _iso(other[2])},
            "members": members, "members_scope": "all" if is_owner else "self", "daily": daily}
