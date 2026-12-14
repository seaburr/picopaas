"""kaisen_builds.used_web: some run of the build used the web tools (blocks adding a database, bucket or volume)

Revision ID: e5a9c2d7b1f3
Revises: b4e7c1a9d3f6
Create Date: 2026-12-13 12:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'e5a9c2d7b1f3'
down_revision: Union[str, None] = 'b4e7c1a9d3f6'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    with op.batch_alter_table('kaisen_builds') as b:
        b.add_column(sa.Column('used_web', sa.Boolean(), nullable=False, server_default=sa.false()))


def downgrade() -> None:
    with op.batch_alter_table('kaisen_builds') as b:
        b.drop_column('used_web')
