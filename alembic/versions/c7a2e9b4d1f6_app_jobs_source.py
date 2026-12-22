"""app_jobs.source: jobs declared in kaisen.json are owned by Kaisen

Revision ID: c7a2e9b4d1f6
Revises: b9e1c5d7a3f2
Create Date: 2026-12-21 18:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'c7a2e9b4d1f6'
down_revision: Union[str, None] = 'b9e1c5d7a3f2'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    with op.batch_alter_table('app_jobs') as b:
        b.add_column(sa.Column('source', sa.String(length=12), server_default='user', nullable=False))


def downgrade() -> None:
    with op.batch_alter_table('app_jobs') as b:
        b.drop_column('source')
