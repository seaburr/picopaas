"""app_runs.exit_code and result_reason: how a one-off run ended

Revision ID: e5b9c2d7a1f4
Revises: d4e8a1c6b2f9
Create Date: 2026-12-22 09:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'e5b9c2d7a1f4'
down_revision: Union[str, None] = 'd4e8a1c6b2f9'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    with op.batch_alter_table('app_runs') as b:
        b.add_column(sa.Column('exit_code', sa.Integer(), nullable=True))
        b.add_column(sa.Column('result_reason', sa.String(length=120), nullable=True))


def downgrade() -> None:
    with op.batch_alter_table('app_runs') as b:
        b.drop_column('result_reason')
        b.drop_column('exit_code')
