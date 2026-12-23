"""kaisen: Sonnet/Opus 5.5 settings become the 5.6 equivalents (same price); run history keeps the 5.5 names

Revision ID: b4e8c1d7a3f9
Revises: a7d3f1b9c2e5
Create Date: 2026-12-23 12:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'b4e8c1d7a3f9'
down_revision: Union[str, None] = 'a7d3f1b9c2e5'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None

MAP = {"claude-sonnet-5-5": "claude-sonnet-5-6", "claude-opus-5-5": "claude-opus-5-6"}


settings = sa.table("kaisen_settings", sa.column("model", sa.String), sa.column("reviewer_model", sa.String))


def _remap(src: dict) -> None:
    for col in (settings.c.model, settings.c.reviewer_model):
        for old, new in src.items():
            op.execute(sa.update(settings).where(col == old).values({col.name: new}))


def upgrade() -> None:
    _remap(MAP)


def downgrade() -> None:
    pass  # 5.6 is a valid model on the previous release too (it was in the price table); nothing to undo
