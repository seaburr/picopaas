"""backup_runs.snapshot_expired_at: retention forgot the run's snapshot, so it can no longer be restored

Revision ID: b4e7c1a9d3f6
Revises: d2f8a6c1b3e5
Create Date: 2026-11-29 18:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'b4e7c1a9d3f6'
down_revision: Union[str, None] = 'd2f8a6c1b3e5'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    with op.batch_alter_table('backup_runs') as b:
        b.add_column(sa.Column('snapshot_expired_at', sa.DateTime(), nullable=True))


def downgrade() -> None:
    with op.batch_alter_table('backup_runs') as b:
        b.drop_column('snapshot_expired_at')
