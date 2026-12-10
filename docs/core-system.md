# Ядро: системные компоненты

Статус: **решения 40–49 приняты 10.12.2026; реализовано в шаге 3.** Шаг 3 [плана этапа 0](plan-stage0.md).
Опирается на [ядро](core.md), [вход и оболочку](core-login.md), [шину](contracts/bus.md)
и [манифест](contracts/manifest.md). Сводка решений — в
[architecture.html](architecture.html).

**Готово, когда** убили контейнер NATS — ядро поднимает его снова и показывает сбой
в журнале «Здоровья».

**Не входит:** учётки модулей, потоки и бакеты (шаг 5); бэкап, дамп и снимок
(шаг 8); обновление образов компонентов по кнопке; TLS внутри сети установки.

## Решения

| # | Развилка | Решение | Почему не другое |
|---|---|---|---|
| 40 | Прокси сокета Docker | свой на Go: список разрешённых путей, проверка тела создания контейнера, тома и сети, действия — только над объектами своей установки | готовые прокси (tecnativa, wollomatic) режут пути, но не читают тело: право создавать контейнеры у них — это privileged-контейнер с `/` хоста |
| 41 | Запуск прокси и связь | тот же образ, подкоманда `docker-proxy`; unix-сокет на томе, который видят только ядро и прокси; прокси без сети и не от root, с группой сокета Docker; при разработке — `tools/dev-up.sh` | отдельный образ — второй выпуск и хеш; TCP во внутренней сети видел бы любой её контейнер; compose — лишняя зависимость установщика |
| 42 | Клиент Docker | свой тонкий клиент на `net/http` через unix-сокет; типы — `github.com/moby/moby/api`; версия API закреплена — `v1.44` (Docker 25 и новее) | `moby/moby/client` — v0.6, до 1.0, тянет 19 модулей с OpenTelemetry; `docker/docker` заморожен на v28 |
| 43 | Имена, сеть, метки, образы | имя установки — префикс всего; одна внутренняя bridge-сеть без выхода наружу; метки `alterme.*` с хешем желаемой конфигурации; образы — по хешу мультиархитектурного индекса в одном файле, обновляет скрипт | без префикса тесты мешают рабочей установке; хеш одной архитектуры ломает arm64 |
| 44 | NATS | образ `nats:2` по хешу, не от root; файл настроек на отдельном томе, NATS видит его только на чтение; перезагрузка — запросом `$SYS.REQ.SERVER.<id>.RELOAD`; JetStream на своём томе; аккаунты `SYS` и `ALTERME`; HTTP-мониторинг выключен | SIGHUP не возвращает ошибку; пересоздание рвёт соединения; мониторинг 8222 показал бы любому контейнеру сети всех клиентов |
| 45 | Учётки nkey | `core` в `ALTERME` с правами на всё, `core-sys` в `SYS` для запросов к серверу; seed — в SQLite ядра; файл настроек генерируется целиком из базы | файлы с seed — второе место хранения вне транзакции; шифровать seed в базе ключом с того же диска бессмысленно |
| 46 | Postgres | `pgvector/pgvector:pg18` по хешу; пароль суперпользователя — в SQLite ядра, в контейнер — файлом; поднимается всегда | свой образ — своя сборка и обновления; pg17 раньше кончит поддержку; ленивый запуск — лишняя ветка, базу просит уже сырьё этапа 1 |
| 47 | Надзор | политика `unless-stopped` и свой цикл сверки; поток событий Docker и полная сверка раз в 30 с; пауза перед перезапуском растёт до 5 минут | после `docker kill` политика Docker контейнер не поднимает (проверено); одни события теряются при обрыве потока |
| 48 | Журнал и «Здоровье» | таблица `component_events` на 90 дней; состояние = контейнер + своя проверка ядра; «Здоровье» опрашивает API раз в 5 с | журнал только в stdout не виден в вебе; Docker HEALTHCHECK — в образе NATS нет оболочки |
| 49 | Тесты | юнит-тесты прокси, сверки и файла настроек; интеграционные Go-тесты с меткой `docker` на настоящем демоне; дым — `docker kill` NATS | одним дымом не проверить перезагрузку учёток |

## Устройство установки

Имя установки задаёт флаг `--install` у ядра и прокси, по умолчанию `alterme`.
Дым работает под именем `alterme-smoke` и рабочей установке не мешает. Ниже `<i>` —
имя установки.

| Что | Имя | Кто создаёт | Кто видит |
|---|---|---|---|
| прокси | контейнер `<i>-proxy` | скрипт запуска | — |
| ядро | контейнер `<i>-core` | скрипт запуска | — |
| NATS | контейнер `<i>-nats` | ядро | — |
| Postgres | контейнер `<i>-postgres` | ядро | — |
| сеть установки | `<i>`, bridge, `internal` | ядро | ядро, NATS, Postgres; модули — с шага 5 |
| данные ядра | том `<i>-core` → `/data` | скрипт | ядро |
| сокет прокси | том `<i>-proxy` → `/run/alterme/proxy` | скрипт | ядро, прокси |
| настройки NATS | том `<i>-nats-conf` | скрипт | ядро (`/run/alterme/nats`), NATS (`/etc/nats`, только чтение) |
| данные NATS | том `<i>-nats` → `/data` | ядро | NATS |
| пароль Postgres | том `<i>-postgres-conf` | скрипт | ядро (`/run/alterme/postgres`), Postgres (`/run/alterme`, только чтение) |
| данные Postgres | том `<i>-postgres` → `/var/lib/postgresql` | ядро | Postgres |

Каталоги `/run/alterme/{proxy,nats,postgres}` в образе ядра принадлежат `nonroot`:
свежий том, смонтированный туда, получает этого владельца — так же, как `/data`.

Ядро подключено к обычной bridge-сети ради порта 8443 и к сети установки — ради
NATS и Postgres. В сеть установки ядро подключает себя само: находит свой контейнер
по меткам `alterme.role=core` и `alterme.install=<i>`. Порты наружу публикует
только ядро; компоненты и модули — никогда.

**Метки** на всём, что создаёт ядро или скрипт:

| Метка | Значение |
|---|---|
| `alterme.install` | имя установки |
| `alterme.role` | `core`, `proxy`, `system`; с шага 5 — `module` |
| `alterme.component` | `nats`, `postgres` |
| `alterme.spec` | SHA-256 желаемой конфигурации контейнера |

Не совпал `alterme.spec` — ядро пересоздаёт контейнер на тех же томах. Так новые
образы компонентов приезжают вместе с новым ядром.

**Образы** закреплены в `core/internal/system/images.go` строками
`<образ>:<тег>@sha256:<хеш индекса>` — хеш мультиархитектурного индекса, одна
строка на amd64 и arm64. Обновляет человек: `tools/pin-images.sh` спрашивает
`docker buildx imagetools inspect` и переписывает файл. Бот — позже.

## Прокси сокета

`alterme-core docker-proxy --install <i> --listen /run/alterme/proxy/docker.sock
--docker /var/run/docker.sock`. Без сети (`--network none`), пользователь `nonroot`
с `--group-add <gid владельца docker.sock>`. Сокет создаётся с правами 0660.

Путь запроса сверяется без префикса версии (`/v1.44/containers/create` →
`/containers/create`). Не в списке — `403` с JSON `{"message": "…"}`, как отвечает
Docker.

| Метод и путь | Условие |
|---|---|
| `GET /_ping`, `GET /version` | — |
| `POST /images/create` | `fromImage` содержит `@sha256:` |
| `GET /images/{name}/json` | — |
| `POST /networks/create` | тело проверено, см. ниже |
| `GET /networks/{id}` | сеть своей установки |
| `POST /networks/{id}/connect` | сеть и контейнер своей установки |
| `POST /volumes/create` | тело проверено |
| `GET /volumes/{name}` | том своей установки |
| `GET /containers/json` | прокси подставляет фильтр `label=alterme.install=<i>` |
| `POST /containers/create` | тело проверено |
| `GET /containers/{id}/json` | контейнер своей установки |
| `POST /containers/{id}/start\|stop\|restart\|kill\|wait` | контейнер своей установки |
| `DELETE /containers/{id}` | контейнер своей установки; из параметров — только `force` |
| `GET /events` | прокси подставляет фильтр метки установки |

У каждого пути — свой список параметров запроса; лишний параметр — `403` (так
закрыты `fromSrc` у скачивания образа и `v` у удаления). Всё прочее — `403`: exec,
archive, attach, logs, build, commit, plugins, swarm, secrets, system, prune, удаление
томов и сетей. Логи и удаление томов появятся с шагом 5.

«Своей установки» — у объекта метка `alterme.install=<i>`; прокси узнаёт это
запросом к Docker перед тем, как пропустить действие.

**Создание сети:** имя `<i>` или с префиксом `<i>-`, метка установки, драйвер
`bridge` или пусто, без `ConfigFrom`, `Ingress`, `Scope=swarm`.

**Создание тома:** имя с префиксом `<i>-`, метка установки, драйвер `local` или
пусто, `DriverOpts` пусты: у драйвера `local` опции `type=none,o=bind` — это
монтирование каталога хоста.

**Создание контейнера:** имя с префиксом `<i>-` (параметр `name`), метки
`alterme.install=<i>` и `alterme.role`; образ — по хешу или id образа. В
`HostConfig` запрещены:

- `Privileged`, `CapAdd`, `Devices`, `DeviceRequests`, `DeviceCgroupRules`;
- `PidMode`, `IpcMode`, `UTSMode`, `UsernsMode`, `CgroupnsMode` = `host`, ссылки на
  чужие контейнеры (`container:<id>`) — тоже;
- `NetworkMode` — кроме `none`, `<i>` и сетей с префиксом `<i>-`;
  в `NetworkingConfig` — только они же;
- `SecurityOpt` с `unconfined` и `no-new-privileges=false`;
- `PortBindings`, `PublishAllPorts`;
- `Binds`; `Mounts` — только `volume` с томом своей установки без `VolumeOptions.DriverConfig`
  и `tmpfs`; `VolumesFrom`;
- `Sysctls`, `Runtime`, `CgroupParent`, `OomKillDisable`, `Links`.

Неизвестные поля тела — отказ: новая версия Docker не откроет ничего молча. Тело
разбирается в типы `moby/moby/api`, проверяется и уходит в Docker заново
закодированным — Docker получает ровно то, что проверено.

Роль контейнера, создаваемого через прокси, — `system` или `module`: ядро и прокси
запускает скрипт, а не ядро.

## Клиент Docker

`core/internal/docker`: `http.Client` с `DialContext` на unix-сокет, путь
`/v1.44/...`, типы из `github.com/moby/moby/api`. Вызовы: ping, pull по хешу (поток
читается до конца, ошибка — из последнего сообщения), inspect образа, сеть (создать,
посмотреть, подключить), том (создать, посмотреть), контейнер (список, создать,
посмотреть, start, stop, wait, удалить), поток событий. `304` (контейнер уже в
нужном состоянии) — успех. Ответ не `2xx` — ошибка с
кодом и сообщением Docker; `404` различается отдельно.

## NATS

Контейнер `<i>-nats` из `nats:2` по хешу. Пользователь `65532`, корень только на
чтение, `CapDrop: ALL`, `no-new-privileges`, память 384 МБ, политика
`unless-stopped`. Команда — `-c /etc/nats/nats.conf`.

Свежий том данных NATS принадлежит root. Перед первым запуском ядро готовит его
одноразовым контейнером `<i>-nats-init` из закреплённого образа Postgres
(`chown 65532:65532 /data`, без сети) и удаляет его. Делается перед каждым
созданием контейнера NATS — это редко, а пропущенный шаг дал бы петлю падений.

Файл настроек ядро генерирует целиком из базы и пишет в
`/run/alterme/nats/nats.conf`: во временный файл рядом и `rename`. В файле только
открытые ключи — секретов нет.

```
# Generated by the AlterMe core from its database. Edits are overwritten.
server_name: alterme
listen: 0.0.0.0:4222
max_payload: 1MB
jetstream {
  store_dir: "/data/jetstream"
  max_memory_store: 64MB
  max_file_store: 10GB
}
accounts {
  SYS {
    users: [
      # core-sys
      {nkey: "U…", permissions: {publish: {allow: ["$SYS.REQ.>"]}, subscribe: {allow: ["_INBOX.>"]}}}
    ]
  }
  ALTERME {
    jetstream: enabled
    users: [
      # core
      {nkey: "U…", permissions: {publish: {allow: [">"]}, subscribe: {allow: [">"]}}}
    ]
  }
}
system_account: SYS
```

Тело сообщения в шине — до 256 КБ ([шина](contracts/bus.md)); `max_payload` с запасом
на заголовки. Без учётки в сервер не войти: пользователя без ключа в файле нет.

Строки файла — в кавычках через `strconv.Quote`: `json.Marshal` превратил бы `>` в
`\u003e`.

**Перезагрузка:** ядро пишет файл, потом шлёт от `core-sys` запрос
`$SYS.REQ.SERVER.<id>.RELOAD` (id — из `$SYS.REQ.SERVER.PING.VARZ`). Ответ с
`error` — `reload_failed` в журнал, файл остаётся новым, ядро повторит на следующей
сверке. Файл изменился, пока соединения `core-sys` нет, — перезагрузка ждёт его. Проверено на NATS 2.15.3: сменённая учётка входит сразу, старая —
отвергнута. Если NATS не запущен, перезагрузка не нужна: он прочтёт файл при старте.

**Проверка здоровья:** соединение ядра как `core` живо, а `$SYS.REQ.SERVER.PING.HEALTHZ`
с `js-enabled-only` отвечает `ok`. HTTP-мониторинг (8222) не включён.

## Учётки и seed

| Учётка | Аккаунт | Права | Зачем |
|---|---|---|---|
| `core` | `ALTERME` | publish и subscribe `>` | потоки, бакеты, `sys.*`, пульсы модулей (шаг 5) |
| `core-sys` | `SYS` | publish `$SYS.REQ.>`, subscribe `_INBOX.>` | перезагрузка и проверка сервера |

Пары ключей создаются при первом старте ядра (`github.com/nats-io/nkeys`) и лежат в
SQLite. Смена учётки: новая пара в той же транзакции, что и старая удаляется, → файл →
перезагрузка → ядро переподключается с новым seed. Кнопки смены на шаге 3 нет;
механизм проверяет интеграционный тест.

## Postgres

Контейнер `<i>-postgres` из `pgvector/pgvector:pg18` по хешу. Стартует как в образе:
root готовит каталоги и переходит на `postgres`. `no-new-privileges`, память 512 МБ,
политика `unless-stopped`, `shm_size` 128 МБ.

- Том `<i>-postgres` → `/var/lib/postgresql`: с pg18 образ держит данные в
  подкаталоге версии `18/docker`, и `pg_upgrade` до следующей мажорной версии
  сможет положить новую рядом.
- Пароль суперпользователя `postgres` — 32 случайных байта в base64url, в SQLite
  ядра. Ядро пишет его в `/run/alterme/postgres/superuser-password` (0644, том видят
  только ядро и Postgres) и передаёт `POSTGRES_PASSWORD_FILE`: окружение видно в
  `docker inspect`, а путь к файлу — нет. Нужен только при первом `initdb`.
- Суперпользователь — только у ядра. Базы и роли модулей — шаг 5.
- Проверка здоровья: `SELECT 1` через `github.com/jackc/pgx/v5` от суперпользователя.

## Надзор

Желаемое состояние — сеть установки, тома, `<i>-nats` и `<i>-postgres` в состоянии
`running` с нужным `alterme.spec`. Цикл в `core/internal/system`:

1. **Сверка** — при старте, раз в 30 секунд, после каждого переподключения к потоку
   событий и по событию:
   - нет прокси — состояние «Docker недоступен», повтор через 5 с;
   - нет сети или тома — создать;
   - ядро не в сети установки — подключить;
   - образа нет — скачать по хешу;
   - нет контейнера — создать и запустить; в журнал `created`, а если компонент уже
     бывал в журнале — `missing` и `recreated`;
   - `alterme.spec` не тот — остановить, удалить, создать заново, в журнал `recreated`;
   - контейнер остановлен — запустить, в журнал `restarted`.
2. **События** — `GET /events` с фильтром метки: `die` (код выхода), `oom`, `start`,
   `destroy`. `die` и `oom` пишутся в журнал сразу и запускают сверку. Свои запуски
   и удаления ядро помечает заранее: их события — не сбой. Чужой `start` — это
   политика Docker, в журнал `started`.
3. **Пауза перед перезапуском** — 1 с, удваивается до 5 минут, сбрасывается после
   10 минут работы без падений. 5 падений за 10 минут — состояние `failing`.
4. **Проверки** — раз в 15 с для здоровых компонентов, раз в 5 с для остальных (см.
   NATS и Postgres). Смена `healthy` ↔ `unhealthy` — в журнал; первые 30 с после
   запуска неудачная проверка — ещё не сбой. Компонент в `starting` становится
   `running` после первой удачной проверки.
5. **Docker** — нет ответа прокси: Docker `unavailable`, компоненты `unknown`, в
   журнал `unavailable`, при возврате — `available`.

Политика `unless-stopped` поднимает упавший компонент, даже когда ядро
остановлено. После `docker kill` или `docker stop` Docker контейнер не поднимает —
это делает сверка.

## Журнал и «Здоровье»

```sql
-- 0002_system.sql
CREATE TABLE nats_users (
  name        TEXT PRIMARY KEY,             -- core, core-sys
  account     TEXT NOT NULL CHECK (account IN ('SYS', 'ALTERME')),
  public_key  TEXT NOT NULL UNIQUE,         -- U…
  seed        BLOB NOT NULL,                -- SU…
  created_at  INTEGER NOT NULL
);

CREATE TABLE component_secrets (
  name        TEXT PRIMARY KEY,             -- postgres.superuser
  value       BLOB NOT NULL,
  created_at  INTEGER NOT NULL
);

CREATE TABLE component_events (
  id          INTEGER PRIMARY KEY,
  at          INTEGER NOT NULL,             -- unix-миллисекунды
  component   TEXT NOT NULL,                -- docker, nats, postgres
  kind        TEXT NOT NULL,                -- created, missing, recreated, restarted,
                                            -- started, exited, oom, failing, unhealthy,
                                            -- healthy, reloaded, reload_failed,
                                            -- unavailable, available
  exit_code   INTEGER,
  message     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX component_events_at ON component_events (at);
```

События старше 90 дней удаляются раз в час.

| Метод | Путь | Что |
|---|---|---|
| GET | `/api/components` | `{"components": [{name, state, health, image, since, checked_at, message}]}`; первым — `docker`; `state` — `running`, `starting`, `restarting`, `failing`, `stopped`, `unknown`, у Docker ещё `unavailable` |
| GET | `/api/components/events?limit=50&before=<id>` | `{"events": [{id, at, component, kind, exit_code, message}]}`, новые сверху; `limit` — 1–200 |

Оба — под входом. **«Здоровье»:** карточки «Ядро», «Docker», «NATS», «Postgres» с
состоянием и временем, лента событий; опрос раз в 5 секунд, пока вкладка видима.

## Запуск при разработке

`tools/dev-up.sh <образ> [имя установки] [порт]` — те же шаги, что сделает
`install.sh`: тома `<i>-core`, `<i>-proxy`, `<i>-nats-conf`, `<i>-postgres-conf`;
контейнер `<i>-proxy` с сокетом Docker, без сети; контейнер `<i>-core` с портом.
Оба с метками, `--restart unless-stopped` и корнем только на чтение (у ядра —
`tmpfs` на `/tmp`). Повторный запуск заменяет прокси и ядро новым образом, тома
остаются. Флаги ядра сверх этого — в `ALTERME_CORE_FLAGS`.
`tools/dev-down.sh [имя] [--volumes]` удаляет всё с меткой установки.

Флаги ядра добавляются: `--install` (по умолчанию `alterme`; латиница в нижнем
регистре, цифры, дефис), `--docker` (`unix:///run/alterme/proxy/docker.sock`; пусто —
без системных компонентов) и `--run` (`/run/alterme`, где смонтированы общие тома).
Без прокси ядро работает, а «Здоровье» показывает «Docker недоступен».

Образы — в `core/internal/system/images.go` полями `Name`, `Tag`, `Digest`: Docker
получает `Name@Digest`, люди видят `Name:Tag`.

## Устройство кода

| Пакет | Что |
|---|---|
| `cmd/alterme-core` | подкоманда `docker-proxy`; флаги `--install`, `--docker`, `--run` у `serve` |
| `internal/docker` | клиент Engine API на unix-сокете |
| `internal/dockerproxy` | обратный прокси и правила |
| `internal/natsconf` | ключи, генерация `nats.conf`, перезагрузка |
| `internal/system` | желаемое состояние, сверка, события, проверки, журнал |
| `internal/store` | миграция `0002`, запросы учёток, секретов и событий |
| `internal/server` | `/api/components`, `/api/components/events` |

Новые зависимости: `github.com/moby/moby/api`, `github.com/nats-io/nats.go`,
`github.com/nats-io/nkeys`, `github.com/jackc/pgx/v5`.

## Проверки

**Юнит-тесты Go:**

- прокси: privileged, `CapAdd`, `Binds`, монтирование `bind`, том с `o=bind`,
  `PidMode=host`, сеть хоста и чужого контейнера, проброс порта, устройства,
  `seccomp=unconfined`, пустой `MaskedPaths`, чужая метка, роль `core`, неизвестное
  поле и параметр, exec, archive, pull по тегу и `fromSrc`, закодированный `/` в
  пути — отказ; правильное создание NATS — пропуск, и Docker получает проверенное
  тело; список и события получают фильтр метки;
- сверка на поддельном Docker: нет контейнера — создан; остановлен — запущен после
  паузы; остановлен без события, пока ядро не следило, — запущен; пропал — `missing`
  и `recreated`; `alterme.spec` другой — пересоздан; петля падений — паузы 1, 2, 4,
  8, 16 с и одна запись `failing`; Docker пропал и вернулся; `unhealthy` только
  после 30 с; запуск политикой Docker — `started`;
- `nats.conf` сверяется с эталонным файлом; seed не попадает в файл;
- миграция `0002` и запросы.

**Интеграционные Go-тесты** (`-tags docker`, в CI в задаче ядра): настоящий прокси на
настоящем демоне отказывает в pull по тегу, privileged, `/` хоста, томе с `o=bind` и
чужом имени, а свой контейнер создаёт, запускает и удаляет; список не показывает
чужие контейнеры. NATS в контейнере читает сгенерированный файл; смена учётки и
перезагрузка: новая входит, старая нет.

**Дым** — [`tools/smoke-core.sh`](../tools/smoke-core.sh): установка `alterme-smoke`
через `dev-up.sh`; прежние проверки входа; `/api/components` — NATS и Postgres
`running` и `healthy`; NATS не от root с корнем на чтение, у прокси нет сети, сеть
установки внутренняя; `docker kill alterme-smoke-nats` → в журнале `exited`, затем
`restarted`, NATS снова `running` и `healthy`; после перезапуска ядра — вход вместо
регистрации, тот же сертификат, NATS снова `healthy`.

**Локально перед PR:** gofmt, go vet, staticcheck, `go test -race` по
`./cmd/... ./internal/...` и с `-tags docker`; npm lint, typecheck, test, build; uv ruff
и pytest; дым в WSL.
