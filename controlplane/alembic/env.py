from alembic import context

from app import models  # noqa: F401 - register tables on Base.metadata
from app.db import Base, engine

config = context.config
target_metadata = Base.metadata


def run_migrations_online() -> None:
    connectable = config.attributes.get("engine") or engine()
    with connectable.connect() as connection:
        # SQLite alters a table by copying it and dropping the original. With foreign
        # keys on, that DROP cascades and deletes every row referencing the table
        # (deployments, jobs, runs, secrets, ...). The pragma only takes effect
        # outside a transaction, so set it before the migration transaction starts.
        connection.exec_driver_sql("PRAGMA foreign_keys=OFF")
        connection.commit()
        context.configure(connection=connection, target_metadata=target_metadata,
                          render_as_batch=True)
        with context.begin_transaction():
            context.run_migrations()
        broken = connection.exec_driver_sql("PRAGMA foreign_key_check").fetchall()
        if broken:
            raise RuntimeError(f"migration left dangling foreign keys: {broken[:5]}")
        connection.exec_driver_sql("PRAGMA foreign_keys=ON")
        connection.commit()


run_migrations_online()
