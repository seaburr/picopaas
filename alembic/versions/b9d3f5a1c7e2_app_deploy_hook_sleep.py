"""apps: inbound deploy hook and manual sleep

Revision ID: b9d3f5a1c7e2
Revises: a4e8b1c7d3f2
Create Date: 2026-12-21 13:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'b9d3f5a1c7e2'
down_revision: Union[str, None] = 'a4e8b1c7d3f2'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    with op.batch_alter_table('apps') as b:
        b.add_column(sa.Column('deploy_hook_hash', sa.String(length=64), nullable=True))
        b.add_column(sa.Column('deploy_hook_prefix', sa.String(length=16), nullable=True))
        b.add_column(sa.Column('deploy_hook_created_at', sa.DateTime(), nullable=True))
        b.add_column(sa.Column('deploy_hook_created_by', sa.Integer(), nullable=True))
        b.add_column(sa.Column('deploy_hook_last_at', sa.DateTime(), nullable=True))
        b.add_column(sa.Column('sleeping', sa.Boolean(), server_default=sa.false(), nullable=False))
        b.add_column(sa.Column('slept_at', sa.DateTime(), nullable=True))
        b.create_unique_constraint('uq_apps_deploy_hook_hash', ['deploy_hook_hash'])


def downgrade() -> None:
    with op.batch_alter_table('apps') as b:
        b.drop_constraint('uq_apps_deploy_hook_hash', type_='unique')
        b.drop_column('slept_at')
        b.drop_column('sleeping')
        b.drop_column('deploy_hook_last_at')
        b.drop_column('deploy_hook_created_by')
        b.drop_column('deploy_hook_created_at')
        b.drop_column('deploy_hook_prefix')
        b.drop_column('deploy_hook_hash')
