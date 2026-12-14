"""kill switch: api_keys disabled_* columns, projects.suspended_kill_user_id

Revision ID: c7d2e9a4b6f1
Revises: e5a9c2d7b1f3
Create Date: 2026-12-13 15:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'c7d2e9a4b6f1'
down_revision: Union[str, None] = 'e5a9c2d7b1f3'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    with op.batch_alter_table('api_keys') as b:
        b.add_column(sa.Column('disabled_at', sa.DateTime(), nullable=True))
        b.add_column(sa.Column('disabled_by', sa.Integer(), nullable=True))
        b.add_column(sa.Column('disabled_reason', sa.String(length=500), nullable=True))
        b.add_column(sa.Column('disabled_via', sa.String(length=16), nullable=True))
    with op.batch_alter_table('projects') as b:
        b.add_column(sa.Column('suspended_kill_user_id', sa.Integer(), nullable=True))


def downgrade() -> None:
    with op.batch_alter_table('projects') as b:
        b.drop_column('suspended_kill_user_id')
    with op.batch_alter_table('api_keys') as b:
        b.drop_column('disabled_via')
        b.drop_column('disabled_reason')
        b.drop_column('disabled_by')
        b.drop_column('disabled_at')
