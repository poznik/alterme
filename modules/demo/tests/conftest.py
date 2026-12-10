import os
from collections.abc import Iterator
from uuid import uuid4

import psycopg
import pytest
from psycopg import sql
from psycopg.conninfo import make_conninfo


@pytest.fixture
def demo_dsn() -> Iterator[str]:
    dsn = os.getenv("ALTERME_DEMO_TEST_DSN")
    if not dsn:
        pytest.skip("set ALTERME_DEMO_TEST_DSN to an isolated test Postgres")
    schema = f"demo_test_{uuid4().hex}"
    with psycopg.connect(dsn, autocommit=True) as conn:
        conn.execute(sql.SQL("CREATE SCHEMA {}").format(sql.Identifier(schema)))
        try:
            yield make_conninfo(dsn, options=f"-c search_path={schema}")
        finally:
            conn.execute(sql.SQL("DROP SCHEMA {} CASCADE").format(sql.Identifier(schema)))
