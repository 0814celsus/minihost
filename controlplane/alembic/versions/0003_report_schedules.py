"""report schedules

Revision ID: 0003
Revises: 0002
"""
from alembic import op
import sqlalchemy as sa

revision = "0003"
down_revision = "0002"
branch_labels = None
depends_on = None


def upgrade() -> None:
    with op.batch_alter_table("jobs") as batch_op:
        batch_op.add_column(sa.Column("kind", sa.String(length=16), nullable=False, server_default="command"))
        batch_op.add_column(sa.Column("doc_path", sa.String(length=1024), nullable=True))
        batch_op.add_column(sa.Column("schedule_spec", sa.Text(), nullable=True))


def downgrade() -> None:
    with op.batch_alter_table("jobs") as batch_op:
        batch_op.drop_column("schedule_spec")
        batch_op.drop_column("doc_path")
        batch_op.drop_column("kind")
