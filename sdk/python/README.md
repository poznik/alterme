# alterme-sdk

SDK модулей AlterMe на Python: конверт шины, запросы, события с повторами и мёртвыми
письмами, файлы через входящие бакеты, проверка пропуска, пульс, настройки, остановка,
журнал JSON; для тестов — тестовая шина, вахтёр и канарейки пропуска.

Устройство и решения — [docs/sdk-python.md](../../docs/sdk-python.md). Контракты —
[docs/contracts](../../docs/contracts/), схемы — [contracts](../../contracts/).

```python
from alterme import Module, Request

app = Module()


@app.rpc("demo.v1", "notes.get", needs_pass=True)
async def get_note(req: Request) -> dict:
    note = await load(req.body["id"])
    req.pass_.require_read(note.spheres)
    return {"text": note.text}


app.run()
```

## Проверки

Тесты шины идут на NATS в контейнере: тот же образ, что у ядра.

```sh
tools/test-nats.sh up        # из корня репозитория; в WSL или Linux с Docker
cd sdk/python
uv sync
uv run ruff check && uv run ruff format --check && uv run mypy
uv run pytest                # без NATS тесты шины пропускаются
tools/test-nats.sh down
```

С Windows pytest достаёт NATS в WSL через `127.0.0.1:14222`. В WSL ставьте
`UV_PROJECT_ENVIRONMENT=$HOME/.venvs/alterme-sdk`, чтобы не испортить `.venv` Windows;
`test-nats.sh` делает это сам. В CI — `ALTERME_REQUIRE_NATS=1`: без NATS тесты падают.
