"""public site: per-project internet flag, invite audience

Revision ID: 0006
Revises: 0005
"""
from alembic import op
import sqlalchemy as sa

revision = "0006"
down_revision = "0005"
branch_labels = None
depends_on = None


def upgrade() -> None:
    with op.batch_alter_table("projects") as b:
        b.add_column(sa.Column("internet", sa.Boolean(), nullable=False, server_default=sa.false()))
    with op.batch_alter_table("project_invites") as b:
        b.add_column(sa.Column("audience", sa.String(length=16), nullable=False, server_default="internal"))


def downgrade() -> None:
    with op.batch_alter_table("project_invites") as b:
        b.drop_column("audience")
    with op.batch_alter_table("projects") as b:
        b.drop_column("internet")
