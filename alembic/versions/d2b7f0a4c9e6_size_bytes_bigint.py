"""app_databases.size_bytes and app_storage.size_bytes in 64 bits, like every other byte count

Revision ID: d2b7f0a4c9e6
Revises: b4e8c1d7a3f9
Create Date: 2026-12-30 20:00:00.000000

"""
from typing import Sequence, Union

from alembic import op
import sqlalchemy as sa

revision: str = 'd2b7f0a4c9e6'
down_revision: Union[str, None] = 'b4e8c1d7a3f9'
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    for table in ('app_databases', 'app_storage'):
        with op.batch_alter_table(table) as b:
            b.alter_column('size_bytes', existing_type=sa.Integer(), type_=sa.BigInteger(), existing_nullable=False)


def downgrade() -> None:
    for table in ('app_databases', 'app_storage'):
        op.execute(f"UPDATE {table} SET size_bytes = 2147483647 WHERE size_bytes > 2147483647")
        with op.batch_alter_table(table) as b:
            b.alter_column('size_bytes', existing_type=sa.BigInteger(), type_=sa.Integer(), existing_nullable=False)
