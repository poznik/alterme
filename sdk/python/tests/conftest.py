import pytest
import pytest_asyncio

from alterme.testing import Bus, Gate, NoTestNats, connect, nats_server, require_nats


@pytest.fixture
def server():
    try:
        return nats_server()
    except NoTestNats as exc:
        if require_nats():
            raise
        pytest.skip(str(exc))


@pytest_asyncio.fixture
async def nc(server):
    client = await connect(server)
    yield client
    await client.close()


@pytest_asyncio.fixture
async def bus(nc):
    b = Bus(nc)
    await b.reset()
    yield b
    await b.reset()


@pytest_asyncio.fixture
async def gate(nc, server):
    g = Gate(proof_seed=server.seed.read_bytes())
    await g.serve(nc)
    return g
