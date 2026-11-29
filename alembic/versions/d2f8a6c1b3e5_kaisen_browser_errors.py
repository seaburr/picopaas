"""kaisen browser errors: projects.kaisen_browser_errors_enabled, kaisen_builds.browser_errors

Revision ID: d2f8a6c1b3e5
Revises: a7d3e1b9c4f2
Create Date: 2026-11-29 12:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'd2f8a6c1b3e5'
down_revision: Union[str, None] = 'a7d3e1b9c4f2'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    with op.batch_alter_table('projects') as b:
        b.add_column(sa.Column('kaisen_browser_errors_enabled', sa.Boolean(), nullable=False, server_default=sa.false()))
    with op.batch_alter_table('kaisen_builds') as b:
        b.add_column(sa.Column('browser_errors', sa.Boolean(), nullable=False, server_default=sa.false()))


def downgrade() -> None:
    with op.batch_alter_table('kaisen_builds') as b:
        b.drop_column('browser_errors')
    with op.batch_alter_table('projects') as b:
        b.drop_column('kaisen_browser_errors_enabled')
