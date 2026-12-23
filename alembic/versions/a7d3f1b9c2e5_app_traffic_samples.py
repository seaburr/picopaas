"""app_traffic_samples: cumulative pod network counters per app (abuse signals)

Revision ID: a7d3f1b9c2e5
Revises: e5b9c2d7a1f4
Create Date: 2026-12-23 09:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'a7d3f1b9c2e5'
down_revision: Union[str, None] = 'e5b9c2d7a1f4'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    op.create_table(
        'app_traffic_samples',
        sa.Column('id', sa.Integer(), nullable=False),
        sa.Column('app_id', sa.Integer(), nullable=False),
        sa.Column('ts', sa.DateTime(), nullable=False),
        sa.Column('rx_bytes', sa.BigInteger(), nullable=False),
        sa.Column('tx_bytes', sa.BigInteger(), nullable=False),
        sa.ForeignKeyConstraint(['app_id'], ['apps.id'], ondelete='CASCADE'),
        sa.PrimaryKeyConstraint('id'),
    )
    op.create_index('ix_app_traffic_samples_app_ts', 'app_traffic_samples', ['app_id', 'ts'])


def downgrade() -> None:
    op.drop_index('ix_app_traffic_samples_app_ts', table_name='app_traffic_samples')
    op.drop_table('app_traffic_samples')
