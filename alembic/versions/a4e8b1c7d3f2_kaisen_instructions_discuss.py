"""kaisen: project instructions, build notes, run mode (discuss)

Revision ID: a4e8b1c7d3f2
Revises: c7d2e9a4b6f1
Create Date: 2026-12-21 12:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'a4e8b1c7d3f2'
down_revision: Union[str, None] = 'c7d2e9a4b6f1'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    for table in ('kaisen_settings', 'kaisen_builds'):
        with op.batch_alter_table(table) as b:
            b.add_column(sa.Column('instructions', sa.Text(), nullable=True))
            b.add_column(sa.Column('instructions_by', sa.Integer(), nullable=True))
            b.add_column(sa.Column('instructions_at', sa.DateTime(), nullable=True))
    with op.batch_alter_table('kaisen_runs') as b:
        b.add_column(sa.Column('mode', sa.String(length=8), server_default='build', nullable=False))


def downgrade() -> None:
    with op.batch_alter_table('kaisen_runs') as b:
        b.drop_column('mode')
    for table in ('kaisen_builds', 'kaisen_settings'):
        with op.batch_alter_table(table) as b:
            b.drop_column('instructions_at')
            b.drop_column('instructions_by')
            b.drop_column('instructions')
