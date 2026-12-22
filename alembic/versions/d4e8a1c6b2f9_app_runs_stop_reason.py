"""app_runs.stop_reason: why the platform stopped an in-flight run (app suspended / asleep)

Revision ID: d4e8a1c6b2f9
Revises: c7a2e9b4d1f6
Create Date: 2026-12-21 19:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'd4e8a1c6b2f9'
down_revision: Union[str, None] = 'c7a2e9b4d1f6'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    with op.batch_alter_table('app_runs') as b:
        b.add_column(sa.Column('stop_reason', sa.String(length=120), nullable=True))


def downgrade() -> None:
    with op.batch_alter_table('app_runs') as b:
        b.drop_column('stop_reason')
