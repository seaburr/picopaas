"""scheduled jobs (cron) and one-off runs: app_jobs, app_runs

Revision ID: b9e1c5d7a3f2
Revises: d4f8a1c6e2b9
Create Date: 2026-12-21 16:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'b9e1c5d7a3f2'
down_revision: Union[str, None] = 'd4f8a1c6e2b9'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    op.create_table(
        'app_jobs',
        sa.Column('id', sa.Integer(), nullable=False),
        sa.Column('app_id', sa.Integer(), nullable=False),
        sa.Column('name', sa.String(length=40), nullable=False),
        sa.Column('schedule', sa.String(length=100), nullable=False),
        sa.Column('command', sa.JSON(), nullable=False),
        sa.Column('enabled', sa.Boolean(), server_default=sa.true(), nullable=False),
        sa.Column('pending_delete', sa.Boolean(), server_default=sa.false(), nullable=False),
        sa.Column('applied_hash', sa.String(length=64), nullable=True),
        sa.Column('created_by', sa.Integer(), nullable=True),
        sa.Column('created_at', sa.DateTime(), nullable=False),
        sa.ForeignKeyConstraint(['app_id'], ['apps.id'], ondelete='CASCADE'),
        sa.PrimaryKeyConstraint('id'),
        sa.UniqueConstraint('app_id', 'name', name='uq_app_jobs_app_name'),
    )
    op.create_table(
        'app_runs',
        sa.Column('id', sa.Integer(), nullable=False),
        sa.Column('app_id', sa.Integer(), nullable=False),
        sa.Column('command', sa.JSON(), nullable=False),
        sa.Column('deadline_seconds', sa.Integer(), nullable=False),
        sa.Column('active_slot', sa.Integer(), nullable=True),
        sa.Column('created_by', sa.Integer(), nullable=True),
        sa.Column('created_at', sa.DateTime(), nullable=False),
        sa.ForeignKeyConstraint(['app_id'], ['apps.id'], ondelete='CASCADE'),
        sa.PrimaryKeyConstraint('id'),
        sa.UniqueConstraint('app_id', 'active_slot', name='uq_app_runs_active'),
    )
    op.create_index('ix_app_runs_app_created', 'app_runs', ['app_id', 'created_at'])


def downgrade() -> None:
    op.drop_index('ix_app_runs_app_created', table_name='app_runs')
    op.drop_table('app_runs')
    op.drop_table('app_jobs')
