# AlterMe

Личный помощник, который разворачивается у себя: собирает почту, мессенджеры и
календари человека или семьи, строит из них слой знаний и выдаёт главное через
ботов — сводки, оповещения, задачи и разговор.

Система модульная. Ядро ставится одной командой и только управляет модулями:
устанавливает их из каталога, настраивает, следит за здоровьем. Вся
функциональность — в модулях: сборщики, хранение, доступ, LLM, обработка,
сценарии, каналы, помощники. Отказ одного модуля не ломает остальные.

## Статус

**Этап 0а завершён.** [Платформа](docs/plan-stage0.md) включает ядро, вахтёра,
[пробный блокнот](docs/demo.md), [обновления, мёртвые письма и снимок установки](docs/core-updates.md).
Приёмка проверяет восстановление блокнота с данными при пустом кеше образов
модулей в Docker.

Идёт [этап 1](docs/plan-stage1.md). В тестовом каталоге есть
[сборщик IMAP](docs/contracts/imap.md), [«Сырьё»](docs/contracts/raw.md)
для приёма писем, настройки источников и поиска,
[маршрутизатор ИИ и коннектор DeepSeek](docs/contracts/llm.md#настройка-в-ядре),
[канал Telegram и помощник](docs/contracts/chat.md). Помощник отвечает на вопрос
цитатами со ссылками на письма. В семейной группе он читает только то, что
доступно всем участникам. Приёмка всей поставки на стенде ещё впереди.

- [Архитектура и принятые решения](docs/architecture.html) — откройте файл в
  браузере.
- [Контракты](docs/contracts/) и их [схемы](contracts/).

## Разработка

| Каталог | Что | Проверки |
|---|---|---|
| `core/` | ядро на Go | `go vet ./cmd/... ./internal/... && go test -race ./cmd/... ./internal/...` (в WSL или Linux) |
| `core/web/` | веб ядра на TypeScript + React | `npm ci && npm run lint && npm test && npm run build` |
| `sdk/python/` | SDK модулей и тесты схем | `tools/test-nats.sh up`, затем `uv sync && uv run ruff check && uv run mypy && uv run pytest` |
| `contracts/` | JSON Schema контрактов с примерами | в тестах SDK |
| `modules/demo/` | пробный блокнот, три версии | после `tools/test-nats.sh up` выполнить `sh tools/test-demo.sh` |
| `modules/raw/` | [сырьё](docs/contracts/raw.md), правила источников, поиск и вложения | после `tools/test-nats.sh up` выполнить `sh tools/test-module.sh raw` |
| `modules/knowledge/` | [знания](docs/contracts/knowledge.md): темы, люди, задачи, правки людей, кнопка «Сделано» | после `tools/test-nats.sh up` выполнить `sh tools/test-module.sh knowledge` |
| `modules/knowledge-builder/` | [построитель знаний](docs/contracts/knowledge.md#построитель-знаний): задачи и сроки из писем, события календаря | после `tools/test-nats.sh up` выполнить `sh tools/test-module.sh knowledge-builder` |
| `modules/collector-imap/` | [почта](docs/contracts/imap.md), два тестовых ящика GreenMail | после `tools/test-nats.sh up` выполнить `sh tools/test-module.sh collector-imap` |
| `modules/collector-caldav/` | [календарь CalDAV](docs/contracts/caldav.md), тестовый сервер Radicale | после `tools/test-nats.sh up` выполнить `sh tools/test-module.sh collector-caldav` |
| `modules/ai-router/` | [маршруты ИИ](docs/contracts/llm.md), сферы и лимиты | после `tools/test-nats.sh up` выполнить `sh tools/test-module.sh ai-router` |
| `modules/llm-deepseek/` | коннектор DeepSeek с имитацией HTTP | после `tools/test-nats.sh up` выполнить `sh tools/test-module.sh llm-deepseek` |
| `modules/channel-telegram/` | [канал Telegram](docs/contracts/chat.md), имитация Bot API | после `tools/test-nats.sh up` выполнить `sh tools/test-module.sh channel-telegram` |
| `modules/assistant/` | помощник, личный и семейный чаты с тестовой моделью и Postgres | после `tools/test-nats.sh up` выполнить `sh tools/test-module.sh assistant` |

Для [приёмки шести модулей](docs/acceptance-stage1.md) на Linux с локальным
Docker и cgroup v2 выполните
`STAGE1_REPORT=/tmp/alterme-stage1-results tools/acceptance.sh alterme-core:test --no-build --stage1`.
Укажите тег заранее собранного образа ядра. Результаты сохраняйте вне репозитория.

Образ ядра: `docker build core`. CI на PR собирает его под amd64 и гоняет дым, в
`main` — ещё и под arm64 и публикует, только если дым прошёл. Проверка образа —
`tools/smoke-core.sh <тег> [--no-build]`: собирает (или берёт готовый), запускает и
регистрирует владельца.

Запустить ядро у себя:

```sh
docker run -d --name alterme-core -p 8443:8443 -v alterme-core:/data ghcr.io/poznik/alterme-core:main
docker logs alterme-core                              # адрес, отпечаток сертификата, одноразовый код
docker exec alterme-core /alterme-core setup-code     # новый код, если старый потерян
```

Откройте `https://<адрес сервера>:8443`, сверьте отпечаток сертификата с журналом и
зарегистрируйтесь кодом. Имена сервера для сертификата — флагом
`--hostnames alterme.example.com,192.0.2.10` после имени образа.

## Лицензия

[Apache-2.0](LICENSE).
