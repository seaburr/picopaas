"""Kaisen tables (docs/design/kaisen.md section 3). MySQL gets MEDIUMTEXT/LONGBLOB; SQLite falls back to Text/LargeBinary."""
from datetime import datetime, timezone
from typing import Optional

from sqlalchemy import JSON, Boolean, Float, ForeignKey, Index, Integer, LargeBinary, String, Text, UniqueConstraint
from sqlalchemy import false as sa_false, true as sa_true
from sqlalchemy.dialects import mysql
from sqlalchemy.orm import Mapped, mapped_column

from app.db import Base

MediumText = Text().with_variant(mysql.MEDIUMTEXT(), "mysql")
LongBlob = LargeBinary().with_variant(mysql.LONGBLOB(), "mysql")
MediumJSON = JSON().with_variant(mysql.JSON(), "mysql")


def _utcnow() -> datetime:
    return datetime.now(timezone.utc).replace(tzinfo=None)


class KaisenSettings(Base):
    __tablename__ = "kaisen_settings"

    project_id: Mapped[int] = mapped_column(ForeignKey("projects.id"), primary_key=True)
    anthropic_key_enc: Mapped[Optional[str]] = mapped_column(Text, nullable=True)
    model: Mapped[str] = mapped_column(String(64), nullable=False)
    effort: Mapped[str] = mapped_column(String(16), nullable=False)
    cap_run: Mapped[float] = mapped_column(Float, nullable=False)
    cap_day: Mapped[float] = mapped_column(Float, nullable=False)
    cap_build: Mapped[float] = mapped_column(Float, nullable=False)
    github_token_enc: Mapped[Optional[str]] = mapped_column(Text, nullable=True)  # the project GitHub token (builds may use it)
    web_access: Mapped[bool] = mapped_column(Boolean, nullable=False, default=False, server_default=sa_false())
    web_allowed_domains: Mapped[Optional[list]] = mapped_column(JSON, nullable=True)  # None/[] = any domain
    reviewer: Mapped[str] = mapped_column(String(8), nullable=False, default="off", server_default="off")  # off | on
    reviewer_model: Mapped[Optional[str]] = mapped_column(String(64), nullable=True)  # None = config default
    package_steward: Mapped[str] = mapped_column(String(8), nullable=False, default="on", server_default="on")  # off | on
    plan_first: Mapped[bool] = mapped_column(Boolean, nullable=False, default=False, server_default=sa_false())  # default for new builds
    updated_by: Mapped[Optional[int]] = mapped_column(ForeignKey("users.id"), nullable=True)
    updated_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)
    # Standing instructions for every run of every build in the project (owner-written, sent after the platform prompt)
    instructions: Mapped[Optional[str]] = mapped_column(Text, nullable=True)
    instructions_by: Mapped[Optional[int]] = mapped_column(Integer, nullable=True)
    instructions_at: Mapped[Optional[datetime]] = mapped_column(nullable=True)


class KaisenBuild(Base):
    __tablename__ = "kaisen_builds"
    __table_args__ = (Index("ix_kaisen_builds_project_deleted", "project_id", "deleted_at"),)

    id: Mapped[int] = mapped_column(primary_key=True)
    project_id: Mapped[int] = mapped_column(ForeignKey("projects.id"), nullable=False)
    created_by: Mapped[int] = mapped_column(ForeignKey("users.id"), nullable=False, index=True)
    name: Mapped[str] = mapped_column(String(255), nullable=False)
    slug: Mapped[str] = mapped_column(String(80), nullable=False, unique=True)
    brief: Mapped[str] = mapped_column(MediumText, nullable=False)
    app_id: Mapped[Optional[int]] = mapped_column(ForeignKey("apps.id", use_alter=True, name="fk_kaisen_builds_app"), nullable=True)
    # idle | queued | running | waiting | done | stopped | error  (mirrors the latest run)
    status: Mapped[str] = mapped_column(String(16), nullable=False, default="idle")
    created_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)
    deleted_at: Mapped[Optional[datetime]] = mapped_column(nullable=True)
    # Output is per build (design section 10)
    output_mode: Mapped[str] = mapped_column(String(16), nullable=False, default="download", server_default="download")
    github_repo: Mapped[str] = mapped_column(String(255), nullable=False, default="", server_default="")
    github_branch: Mapped[str] = mapped_column(String(255), nullable=False, default="", server_default="")
    push_on_finish: Mapped[bool] = mapped_column(Boolean, nullable=False, default=True, server_default=sa_true())
    open_pr: Mapped[bool] = mapped_column(Boolean, nullable=False, default=False, server_default=sa_false())
    github_auth: Mapped[str] = mapped_column(String(16), nullable=False, default="project", server_default="project")
    github_token_enc: Mapped[Optional[str]] = mapped_column(Text, nullable=True)  # only when github_auth == "build"
    # latest generated-test result, parsed from the preview's boot log (app/kaisen/testresults.py)
    test_status: Mapped[Optional[str]] = mapped_column(String(16), nullable=True)  # running|pass|fail|timeout
    test_ran_at: Mapped[Optional[datetime]] = mapped_column(nullable=True)
    test_tail: Mapped[Optional[str]] = mapped_column(Text, nullable=True)
    forked_from_id: Mapped[Optional[int]] = mapped_column(Integer, nullable=True)  # no FK: the source may be deleted later
    forked_from_snapshot_id: Mapped[Optional[int]] = mapped_column(Integer, nullable=True)
    plan_first: Mapped[bool] = mapped_column(Boolean, nullable=False, default=False, server_default=sa_false())  # confirm the plan before building
    # Per-build opt-in for browser error reporting; only effective while the project flag allows it (kaisen/browsererrors.py).
    browser_errors: Mapped[bool] = mapped_column(Boolean, nullable=False, default=False, server_default=sa_false())
    # Some run of this build used web search/fetch: page text may sit in files or summaries, so while the admin setting
    # kaisen_web_blocked_with_app_credentials is on the preview can't get a database, bucket or volume. Forks inherit it.
    used_web: Mapped[bool] = mapped_column(Boolean, nullable=False, default=False, server_default=sa_false())
    # Per-build notes, sent with the project instructions (a fork copies them)
    instructions: Mapped[Optional[str]] = mapped_column(Text, nullable=True)
    instructions_by: Mapped[Optional[int]] = mapped_column(Integer, nullable=True)
    instructions_at: Mapped[Optional[datetime]] = mapped_column(nullable=True)


class KaisenFile(Base):
    __tablename__ = "kaisen_files"
    __table_args__ = (UniqueConstraint("build_id", "path", name="uq_kaisen_file_path"),)

    id: Mapped[int] = mapped_column(primary_key=True)
    build_id: Mapped[int] = mapped_column(ForeignKey("kaisen_builds.id"), nullable=False)
    path: Mapped[str] = mapped_column(String(200), nullable=False)
    content: Mapped[str] = mapped_column(MediumText, nullable=False)
    size: Mapped[int] = mapped_column(Integer, nullable=False, default=0)


class KaisenRun(Base):
    __tablename__ = "kaisen_runs"
    __table_args__ = (Index("ix_kaisen_runs_status", "status"),)

    id: Mapped[int] = mapped_column(primary_key=True)
    build_id: Mapped[int] = mapped_column(ForeignKey("kaisen_builds.id"), nullable=False, index=True)
    status: Mapped[str] = mapped_column(String(16), nullable=False, default="queued")  # queued|running|waiting|done|stopped|error
    kind: Mapped[str] = mapped_column(String(16), nullable=False, default="build")  # build | feedback | resume
    # build | discuss: a discuss run reads files and answers; the tool registry refuses every write (app/kaisen/llm.py TOOL_MODES)
    mode: Mapped[str] = mapped_column(String(8), nullable=False, default="build", server_default="build")
    messages: Mapped[list] = mapped_column(MediumJSON, nullable=False, default=list)
    pending: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)
    summary: Mapped[Optional[str]] = mapped_column(Text, nullable=True)
    suggestions: Mapped[Optional[list]] = mapped_column(JSON, nullable=True)  # "Next: ..." chips parsed from the summary
    review: Mapped[Optional[dict]] = mapped_column(JSON, nullable=True)  # reviewer verdict: {verdict, findings, model, note}; the package steward's result is under key "packages"
    error: Mapped[Optional[str]] = mapped_column(Text, nullable=True)
    cost_usd: Mapped[float] = mapped_column(Float, nullable=False, default=0.0)
    lease_token: Mapped[Optional[str]] = mapped_column(String(64), nullable=True)
    last_progress_at: Mapped[Optional[datetime]] = mapped_column(nullable=True)  # watchdog: last sign of life of the in-flight step
    hang_retries: Mapped[int] = mapped_column(Integer, nullable=False, default=0, server_default="0")
    attempt: Mapped[int] = mapped_column(Integer, nullable=False, default=0, server_default="0")  # bumped on interrupt: fences late steps
    error_reason: Mapped[Optional[str]] = mapped_column(String(16), nullable=True)  # "hung" when the watchdog gave up
    started_by: Mapped[Optional[int]] = mapped_column(Integer, nullable=True)  # member whose spend this run counts against
    created_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)
    finished_at: Mapped[Optional[datetime]] = mapped_column(nullable=True)


class KaisenEvent(Base):
    __tablename__ = "kaisen_events"
    __table_args__ = (Index("ix_kaisen_events_project_at", "project_id", "at"),)

    id: Mapped[int] = mapped_column(primary_key=True)
    # run_id/build_id are NULL for an Improve brief press (kind "improve") until a build created from that brief claims it
    run_id: Mapped[Optional[int]] = mapped_column(ForeignKey("kaisen_runs.id"), nullable=True, index=True)
    build_id: Mapped[Optional[int]] = mapped_column(Integer, nullable=True, index=True)  # no FK: events outlive a deleted build for 90 days
    project_id: Mapped[int] = mapped_column(Integer, nullable=False)
    model: Mapped[str] = mapped_column(String(64), nullable=False)
    input_tokens: Mapped[int] = mapped_column(Integer, nullable=False, default=0)
    cache_write_tokens: Mapped[int] = mapped_column(Integer, nullable=False, default=0)
    cache_read_tokens: Mapped[int] = mapped_column(Integer, nullable=False, default=0)
    output_tokens: Mapped[int] = mapped_column(Integer, nullable=False, default=0)
    web_searches: Mapped[int] = mapped_column(Integer, nullable=False, default=0, server_default="0")
    user_id: Mapped[Optional[int]] = mapped_column(Integer, nullable=True, index=True)  # member who started the run
    usd: Mapped[float] = mapped_column(Float, nullable=False, default=0.0)
    kind: Mapped[Optional[str]] = mapped_column(String(16), nullable=True)  # "improve" for Improve brief presses; NULL for run events
    at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)


class KaisenInbox(Base):
    __tablename__ = "kaisen_inbox"

    id: Mapped[int] = mapped_column(primary_key=True)
    build_id: Mapped[int] = mapped_column(ForeignKey("kaisen_builds.id"), nullable=False, index=True)
    run_id: Mapped[Optional[int]] = mapped_column(Integer, nullable=True)
    kind: Mapped[str] = mapped_column(String(16), nullable=False)  # question|budget|refusal|error|push|deploy
    text: Mapped[str] = mapped_column(Text, nullable=False)
    answer: Mapped[Optional[str]] = mapped_column(Text, nullable=True)
    status: Mapped[str] = mapped_column(String(16), nullable=False, default="open")  # open | closed
    created_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)


class KaisenBundle(Base):
    __tablename__ = "kaisen_bundles"

    id: Mapped[int] = mapped_column(primary_key=True)
    build_id: Mapped[int] = mapped_column(ForeignKey("kaisen_builds.id"), nullable=False, index=True)
    token_hash: Mapped[str] = mapped_column(String(64), nullable=False, unique=True)
    sha256: Mapped[str] = mapped_column(String(64), nullable=False)
    data: Mapped[bytes] = mapped_column(LongBlob, nullable=False)
    created_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)


class KaisenPreviewLog(Base):
    """Latest redacted tail of a preview app's logs. Written by the reconciler (the only pod with cluster access) while
    the build has an active run; read by the worker for deploy_preview. One row per app, replaced on each snapshot."""
    __tablename__ = "kaisen_preview_logs"

    app_id: Mapped[int] = mapped_column(ForeignKey("apps.id"), primary_key=True)
    text: Mapped[str] = mapped_column(MediumText, nullable=False)
    captured_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)


class KaisenMemberLimit(Base):
    """Optional per-member spend caps set by project owners (USD). NULL = no limit of that kind."""
    __tablename__ = "kaisen_member_limits"

    project_id: Mapped[int] = mapped_column(ForeignKey("projects.id"), primary_key=True)
    user_id: Mapped[int] = mapped_column(ForeignKey("users.id"), primary_key=True)
    cap_day: Mapped[Optional[float]] = mapped_column(Float, nullable=True)  # this member's spend per UTC day, all builds
    cap_build: Mapped[Optional[float]] = mapped_column(Float, nullable=True)  # this member's spend on any one build
    updated_by: Mapped[Optional[int]] = mapped_column(ForeignKey("users.id"), nullable=True)
    updated_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)


class KaisenSecret(Base):
    """A build-level secret a member set: Fernet-encrypted value, merged into the preview app's env on deploy.
    Never sent to the model (it sees names only), never returned in plain."""
    __tablename__ = "kaisen_secrets"
    __table_args__ = (UniqueConstraint("build_id", "name", name="uq_kaisen_secret_name"),)

    id: Mapped[int] = mapped_column(primary_key=True)
    build_id: Mapped[int] = mapped_column(ForeignKey("kaisen_builds.id"), nullable=False, index=True)
    name: Mapped[str] = mapped_column(String(64), nullable=False)
    value_enc: Mapped[str] = mapped_column(Text, nullable=False)
    updated_by: Mapped[Optional[int]] = mapped_column(ForeignKey("users.id"), nullable=True)
    updated_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)


class KaisenSnapshot(Base):
    """Restore point: the build's files (zlib-compressed JSON {path: content}) at a run start or before a restore."""
    __tablename__ = "kaisen_snapshots"

    id: Mapped[int] = mapped_column(primary_key=True)
    build_id: Mapped[int] = mapped_column(ForeignKey("kaisen_builds.id", ondelete="CASCADE"), nullable=False, index=True)
    run_id: Mapped[Optional[int]] = mapped_column(Integer, nullable=True)
    kind: Mapped[str] = mapped_column(String(16), nullable=False)  # run_start | before_restore | pre_foundation
    created_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)
    files_count: Mapped[int] = mapped_column(Integer, nullable=False, default=0)
    bytes: Mapped[int] = mapped_column(Integer, nullable=False, default=0)  # uncompressed total
    sha256: Mapped[str] = mapped_column(String(64), nullable=False)
    blob: Mapped[bytes] = mapped_column(LongBlob, nullable=False)


class KaisenAsset(Base):
    """An uploaded file (docs/design/kaisen.md section 16). kind "asset" is a re-encoded image shipped in the bundle at
    `uploads/<name>`; kind "reference" is text the model may read through read_reference and is never deployed. Kept apart
    from kaisen_files on purpose: the model-writable Workspace never touches it. List queries must defer `data`."""
    __tablename__ = "kaisen_assets"
    __table_args__ = (UniqueConstraint("build_id", "path", name="uq_kaisen_asset_path"),
                      Index("ix_kaisen_assets_sha256", "sha256"), Index("ix_kaisen_assets_orig_sha256", "orig_sha256"))

    id: Mapped[int] = mapped_column(primary_key=True)
    build_id: Mapped[int] = mapped_column(ForeignKey("kaisen_builds.id"), nullable=False, index=True)
    kind: Mapped[str] = mapped_column(String(16), nullable=False)  # asset | reference
    path: Mapped[str] = mapped_column(String(120), nullable=False)  # uploads/<name> (asset) or <name> (reference), generated
    name_orig: Mapped[str] = mapped_column(String(100), nullable=False, default="")  # display only, never used elsewhere
    mime: Mapped[str] = mapped_column(String(32), nullable=False)  # from detection, never from the client
    ext: Mapped[str] = mapped_column(String(8), nullable=False)
    size: Mapped[int] = mapped_column(Integer, nullable=False)  # stored bytes
    sha256: Mapped[str] = mapped_column(String(64), nullable=False)  # of the stored bytes
    orig_sha256: Mapped[str] = mapped_column(String(64), nullable=False)  # of the bytes as received (before re-encode)
    width: Mapped[Optional[int]] = mapped_column(Integer, nullable=True)
    height: Mapped[Optional[int]] = mapped_column(Integer, nullable=True)
    description: Mapped[str] = mapped_column(String(200), nullable=False, default="")
    version: Mapped[int] = mapped_column(Integer, nullable=False, default=1, server_default="1")
    # The run (message) this file was attached to: NULL until the next run is created, which claims every unbound upload.
    run_id: Mapped[Optional[int]] = mapped_column(Integer, nullable=True)
    data: Mapped[bytes] = mapped_column(LongBlob, nullable=False)
    created_by: Mapped[Optional[int]] = mapped_column(ForeignKey("users.id"), nullable=True)
    created_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)
    updated_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)


class KaisenUploadBlock(Base):
    """Exact-hash blocklist filled by admin takedowns: an upload whose received or stored sha256 is listed is refused."""
    __tablename__ = "kaisen_upload_blocklist"

    id: Mapped[int] = mapped_column(primary_key=True)
    sha256: Mapped[str] = mapped_column(String(64), nullable=False, unique=True)
    reason: Mapped[str] = mapped_column(String(200), nullable=False, default="")
    added_by: Mapped[Optional[int]] = mapped_column(ForeignKey("users.id"), nullable=True)
    created_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)


class KaisenPush(Base):
    """One GitHub push job. The request returns 202 with the id; a thread finishes it and the UI polls."""
    __tablename__ = "kaisen_pushes"

    id: Mapped[int] = mapped_column(primary_key=True)
    build_id: Mapped[int] = mapped_column(ForeignKey("kaisen_builds.id"), nullable=False, index=True)
    started_by: Mapped[Optional[int]] = mapped_column(Integer, nullable=True)
    status: Mapped[str] = mapped_column(String(16), nullable=False, default="running")  # running | done | error
    message: Mapped[Optional[str]] = mapped_column(Text, nullable=True)  # redacted result or plain-language error
    error_code: Mapped[Optional[str]] = mapped_column(String(32), nullable=True)
    url: Mapped[Optional[str]] = mapped_column(String(500), nullable=True)
    pr_url: Mapped[Optional[str]] = mapped_column(String(500), nullable=True)
    created_at: Mapped[datetime] = mapped_column(default=_utcnow, nullable=False)
    finished_at: Mapped[Optional[datetime]] = mapped_column(nullable=True)
