"""Moving a build out of Kaisen, and back (docs/design/kaisen-moving-out.md).

A build that has moved out is read-only and its app is an ordinary one: same address, database, bucket, volume, secrets and
code. `KaisenBuild.status` is "moved"; the build keeps `app_id`, and the app loses `kaisen_build_id`."""
from sqlalchemy import select, update
from sqlalchemy.orm import Session

from app import config, jobs, models, notifications, projects

from . import builder, deploy
from .github import EDITED_OUTSIDE
from .models import KaisenBuild, KaisenPush

MOVED = "moved"
SO_MOVED = " So the build has moved out of Kaisen."
READ_ONLY = "This build has moved out of Kaisen, so it can't be changed here. You can fork it, or return it to Kaisen."
OWN_IMAGE = "The app has its own image now. Fork this build to go on with Kaisen's version."


class NotNow(Exception):
    """Why a build can't move right now, for the person who asked."""


def _repository(image: str) -> str:
    """An image reference without its tag and digest."""
    image = image.split("@")[0]
    path, _, name = image.rpartition("/")
    return f"{path}/{name.split(':')[0]}"


def on_runtime(image: str) -> bool:
    """Whether this is Kaisen's own image, of any version: the app's code is the bundle that Kaisen made."""
    return bool(config.KAISEN_RUNTIME_IMAGE) and _repository(image) == _repository(config.KAISEN_RUNTIME_IMAGE)


def app_of(db: Session, b: KaisenBuild) -> models.App | None:
    """The app that a build left behind."""
    a = db.get(models.App, b.app_id) if b.app_id else None
    return a if a is not None and a.deleted_at is None else None


def move_out(db: Session, build_id: int, project_id: int, why: str | None = None) -> bool:
    """False if it has moved already. `why`: somebody changed the code outside Kaisen, which the app's channels hear about."""
    projects.lock_project(db, project_id)
    b = db.get(KaisenBuild, build_id)
    if b is None or b.deleted_at is not None or b.status == MOVED:
        db.rollback()
        return False
    run = builder.latest_run(db, b.id)
    if run is not None and run.status in builder.ACTIVE:
        db.rollback()
        raise NotNow("Kaisen is working on this build. Stop the run first, or wait until it's done.")
    app = deploy.live_app(db, b)
    b.status = MOVED
    if app is not None:
        app.kaisen_build_id = None
        db.execute(update(models.AppJob).where(models.AppJob.app_id == app.id, models.AppJob.source == jobs.SOURCE_KAISEN)
                   .values(source=jobs.SOURCE_USER))
        if why:
            notifications.notify(db, app.id, "moved_out", why + " It still runs Kaisen's last version.")
    db.commit()
    return True


def _why_not_back(b: KaisenBuild, app: models.App | None) -> str | None:
    if app is None:
        return None
    if app.project_id != b.project_id:
        return "The app is in another project now. Fork this build to go on with Kaisen's version."
    if not on_runtime(app.image) or not all(on_runtime(h.image_ref) for h in app.image_history):
        return OWN_IMAGE
    return None


def come_back(db: Session, build_id: int, project_id: int, branch: str | None) -> None:
    """Kaisen goes on from its own copy. `branch`: where it pushes from now on, if the old one has somebody else's changes."""
    projects.lock_project(db, project_id)
    b = db.get(KaisenBuild, build_id)
    no = "This build is in Kaisen already."
    if b is not None and b.status == MOVED:
        app = app_of(db, b)
        no = _why_not_back(b, app)
    if no:
        db.rollback()
        raise NotNow(no)
    run = builder.latest_run(db, b.id)
    b.status = run.status if run is not None else "idle"
    if branch:
        b.github_branch = branch
    for j in db.scalars(select(KaisenPush).where(KaisenPush.build_id == b.id, KaisenPush.error_code == EDITED_OUTSIDE)):
        j.error_code = None  # settled
    if app is not None:
        app.kaisen_build_id = b.id
        try:
            names = [j["name"] for j in deploy.wanted_resources(db, b).jobs]
        except deploy.DeployError:  # the next deployment says what is wrong with kaisen.json
            names = []
        db.execute(update(models.AppJob).where(models.AppJob.app_id == app.id, models.AppJob.name.in_(names))
                   .values(source=jobs.SOURCE_KAISEN))
    db.commit()


def view(db: Session, b: KaisenBuild) -> dict | None:
    """What the build's page shows when it has moved out."""
    if b.status != MOVED:
        return None
    app = app_of(db, b)
    push = db.scalars(select(KaisenPush).where(KaisenPush.build_id == b.id).order_by(KaisenPush.id.desc())).first()
    edited = push is not None and push.error_code == EDITED_OUTSIDE
    return {"reason": "edited" if edited else "by_hand", "message": push.message if edited else None, "url": push.url if edited else None,
            "app_id": app.id if app else None, "app_name": app.name if app else None, "stuck": _why_not_back(b, app)}


def app_view(db: Session, app: models.App) -> dict | None:
    """The same for the app's page, with what somebody needs to build an image of their own. None: it isn't one of these."""
    b = None if app.kaisen_build_id else db.scalars(
        select(KaisenBuild).where(KaisenBuild.app_id == app.id).order_by(KaisenBuild.id.desc())).first()
    if b is None:
        return None
    ours = b.project_id == app.project_id  # people of another project that has the app now don't learn about the build
    here = ours and b.deleted_at is None
    out = view(db, b) if here else None
    return {"build_id": b.id if here else None, "build_name": b.name if ours else None, "on_runtime": on_runtime(app.image),
            "reason": out["reason"] if out else None, "message": out["message"] if out else None, "url": out["url"] if out else None,
            "stuck": out["stuck"] if out else None, "repo": (b.github_repo or None) if ours else None,
            "branch": (b.github_branch or f"kaisen/{b.slug}") if ours else None, "health_path": deploy.health_path(db, b) if here else None,
            "dockerfile": any(p == "Dockerfile" for p, _ in builder.Workspace(db, b.id).list()) if here else None}


def leave_runtime(app: models.App) -> None:
    """The app gets an image of its own: what only Kaisen's image uses goes. The bundle's address stays, for a rollback."""
    drop = {config.KAISEN_FOUNDATION_TEST_SECRET, config.KAISEN_BROWSER_ERRORS_TOKEN_ENV, "KAISEN_BROWSER_ERRORS"}
    for v in [v for v in app.env_vars if v.key in drop]:
        app.env_vars.remove(v)
