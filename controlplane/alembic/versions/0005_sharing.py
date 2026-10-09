"""ownership, publisher role, sharing roles and invites

Revision ID: 0005
Revises: 0004
"""
from alembic import op
import sqlalchemy as sa

revision = "0005"
down_revision = "0004"
branch_labels = None
depends_on = None


def upgrade() -> None:
    with op.batch_alter_table("users") as b:
        b.add_column(sa.Column("is_publisher", sa.Boolean(), nullable=False, server_default=sa.false()))
    with op.batch_alter_table("projects") as b:
        b.add_column(sa.Column("owner_id", sa.Integer(), nullable=True))
        b.create_foreign_key("fk_projects_owner_id_users", "users", ["owner_id"], ["id"], ondelete="SET NULL")
    with op.batch_alter_table("project_access") as b:
        b.add_column(sa.Column("role", sa.String(length=16), nullable=False, server_default="viewer"))
    op.create_table(
        "project_invites",
        sa.Column("id", sa.Integer(), nullable=False),
        sa.Column("project_id", sa.Integer(), nullable=False),
        sa.Column("username", sa.String(length=255), nullable=False),
        sa.Column("role", sa.String(length=16), nullable=False),
        sa.Column("invited_by_id", sa.Integer(), nullable=True),
        sa.Column("created_at", sa.DateTime(), nullable=False),
        sa.ForeignKeyConstraint(["project_id"], ["projects.id"], ondelete="CASCADE"),
        sa.ForeignKeyConstraint(["invited_by_id"], ["users.id"], ondelete="SET NULL"),
        sa.PrimaryKeyConstraint("id"),
        sa.UniqueConstraint("project_id", "username"),
    )
    with op.batch_alter_table("project_invites") as b:
        b.create_index("ix_project_invites_project_id", ["project_id"])


def downgrade() -> None:
    op.drop_table("project_invites")
    with op.batch_alter_table("project_access") as b:
        b.drop_column("role")
    with op.batch_alter_table("projects") as b:
        b.drop_constraint("fk_projects_owner_id_users", type_="foreignkey")
        b.drop_column("owner_id")
    with op.batch_alter_table("users") as b:
        b.drop_column("is_publisher")
