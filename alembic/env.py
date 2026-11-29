import logging

from sqlalchemy import create_engine
from sqlalchemy import pool

from alembic import context

from app import models  # noqa: F401  (ensures models are registered on Base.metadata)
from app.config import DATABASE_URL
from app import logging_setup
from app.db import Base
from app.db_tls import engine_url_and_args

# this is the Alembic Config object, which provides
# access to the values within the .ini file in use.
config = context.config

# Interpret the config file for Python logging.
# This line sets up loggers basically.
if config.config_file_name is not None:
    # The platform log format (docs/OPERATIONS.md "Log format"), not alembic.ini's own [formatter_generic], so migration
    # output reads like every other platform line. disable_existing_loggers is False in logging_setup.config_dict.
    logging_setup.configure("INFO")
    logging.getLogger("sqlalchemy").setLevel(logging.WARNING)  # alembic.ini's default: no SQL echo

# DATABASE_URL (env-driven, see app/config.py) is the single source of truth
# for the connection string, so alembic.ini never carries a real URL.
config.set_main_option("sqlalchemy.url", DATABASE_URL.replace("%", "%%"))  # configparser interpolation

target_metadata = Base.metadata

# other values from the config, defined by the needs of env.py,
# can be acquired:
# my_important_option = config.get_main_option("my_important_option")
# ... etc.


def run_migrations_offline() -> None:
    """Run migrations in 'offline' mode.

    This configures the context with just a URL
    and not an Engine, though an Engine is acceptable
    here as well.  By skipping the Engine creation
    we don't even need a DBAPI to be available.

    Calls to context.execute() here emit the given string to the
    script output.

    """
    url = config.get_main_option("sqlalchemy.url")
    context.configure(
        url=url,
        target_metadata=target_metadata,
        literal_binds=True,
        dialect_opts={"paramstyle": "named"},
    )

    with context.begin_transaction():
        context.run_migrations()


def run_migrations_online() -> None:
    """Run migrations in 'online' mode.

    In this scenario we need to create an Engine
    and associate a connection with the context.

    """
    # Same URL/TLS handling as the app engine (ssl_ca query param -> SSLContext), see app/db_tls.py.
    url, connect_args = engine_url_and_args(DATABASE_URL)
    connectable = create_engine(url, connect_args=connect_args, poolclass=pool.NullPool)

    with connectable.connect() as connection:
        context.configure(
            connection=connection, target_metadata=target_metadata
        )

        with context.begin_transaction():
            context.run_migrations()


if context.is_offline_mode():
    run_migrations_offline()
else:
    run_migrations_online()
