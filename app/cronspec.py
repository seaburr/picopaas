"""Standard 5-field cron validation for scheduled jobs (minute hour day-of-month month day-of-week, UTC).

Numbers, `*`, lists (`1,15`), ranges (`1-5`), steps (`*/10`, `0-30/5`, `5/15`) only: no names, no `?`, no `@hourly` macros.
`min_gap_minutes` is the shortest time between two firings that can happen on one day, used to refuse schedules that fire
more often than config.JOB_MIN_INTERVAL_MINUTES. Day-of-month / month / day-of-week can only make gaps longer, so the
minute and hour fields alone decide it (the next day is assumed to fire too, which is the strictest reading)."""
from __future__ import annotations

import hashlib

from app import config


def _num(text: str) -> bool:
    """ASCII digits only: str.isdigit() also accepts Arabic-Indic / fullwidth numerals, which Kubernetes rejects."""
    return bool(text) and text.isascii() and text.isdigit()

_FIELDS = (("minute", 0, 59), ("hour", 0, 23), ("day of month", 1, 31), ("month", 1, 12), ("day of week", 0, 7))


class ScheduleError(ValueError):
    pass


def _field(text: str, label: str, lo: int, hi: int) -> set[int]:
    values: set[int] = set()
    for part in text.split(","):
        if not part:
            raise ScheduleError(f"The {label} field has an empty list entry.")
        rng, _, step_s = part.partition("/")
        if "/" in part and not _num(step_s):
            raise ScheduleError(f"The {label} field has a bad step.")
        step = int(step_s) if step_s else 1
        if step < 1:
            raise ScheduleError(f"The {label} field has a step below 1.")
        if rng == "*":
            a, b = lo, hi
        elif "-" in rng:
            x, _, y = rng.partition("-")
            if not (_num(x) and _num(y)):
                raise ScheduleError(f"The {label} field has a bad range.")
            a, b = int(x), int(y)
        elif _num(rng):
            a = int(rng)
            b = hi if step_s else a  # `5/15` means 5 through the maximum, every 15
        else:
            raise ScheduleError(f"The {label} field must use numbers, *, lists, ranges or steps.")
        if not (lo <= a <= hi and lo <= b <= hi) or a > b:
            raise ScheduleError(f"The {label} field is out of range ({lo}-{hi}).")
        values.update(range(a, b + 1, step))
    return values


def parse(schedule: str) -> list[set[int]]:
    if not isinstance(schedule, str) or len(schedule) > config.JOB_SCHEDULE_MAX:
        raise ScheduleError("The schedule is too long.")
    parts = schedule.split()
    if len(parts) != 5:
        raise ScheduleError("A schedule needs five fields: minute hour day-of-month month day-of-week.")
    return [_field(p, label, lo, hi) for p, (label, lo, hi) in zip(parts, _FIELDS)]


def min_gap_minutes(schedule: str) -> int:
    minutes, hours = parse(schedule)[:2]
    fire = sorted(h * 60 + m for h in hours for m in minutes)
    gaps = [b - a for a, b in zip(fire, fire[1:])]
    gaps.append(24 * 60 - fire[-1] + fire[0])  # last firing of a day to the first of the next
    return min(gaps)


def validate(schedule: str) -> str:
    """The schedule with single spaces, or ScheduleError."""
    gap = min_gap_minutes(schedule)
    if gap < config.JOB_MIN_INTERVAL_MINUTES:
        raise ScheduleError(f"That schedule can fire every {gap} minute(s). The shortest allowed interval is "
                            f"{config.JOB_MIN_INTERVAL_MINUTES} minutes.")
    return " ".join(schedule.split())


def effective(schedule: str, app_id: int) -> str:
    """The schedule actually rendered into the CronJob: a minute field of `0` (or `*/N`, which also fires on minute 0) is
    shifted by a fixed per-app offset (0..JOBS_JITTER_MINUTES-1) so the apps' hourly/daily jobs don't all start in the same
    minute on a one-node cluster. Anything else, and an offset of 0, comes back unchanged. The stored schedule never changes."""
    n = config.JOBS_JITTER_MINUTES
    parts = schedule.split()
    if n <= 1 or len(parts) != 5:
        return schedule
    off = int(hashlib.sha256(str(int(app_id)).encode()).hexdigest(), 16) % n
    minute = parts[0]
    if minute == "0":
        parts[0] = str(off) if off else "0"
    elif minute.startswith("*/") and _num(minute[2:]) and int(minute[2:]) > 0:
        step = int(minute[2:])
        if 60 % step == 0 and off % step:  # K236: only steps that divide 60 keep every gap (incl. the hour wrap) at `step`
            parts[0] = f"{off % step}-59/{step}"
    return " ".join(parts)
