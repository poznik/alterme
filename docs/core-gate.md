# Вахтёр и прокси страниц

Статус: **решения 83–97 приняты 10.12.2026.** Шаг 6
[плана этапа 0](plan-stage0.md). Опирается на [пропуск](contracts/pass.md),
[системные компоненты](core-system.md), [экземпляры](core-instances.md),
[вход и оболочку](core-login.md) и [SDK](sdk-python.md). Сводка решений — в
[architecture.html](architecture.html).

**Готово, когда** пропуск выдаётся только по правилам
[пропуска](contracts/pass.md), страница вахтёра работает через прокси ядра на
отдельном origin с подписанными запросами, живая канарейка видна в «Здоровье»
и ловит утечку, а при остановленном ядре вахтёр продолжает выдавать пропуска.

**Не входит:** места от канала (`evt.channel.place-seen.v1`) и «первое место»
мастера — этап 1; вход участников в веб — с атласом, этап 1; страницы модулей
из каталога (`manifest.ui`) — шаг 7 вместе с `demo` (на том же прокси ядра);
журнал выдач владельца данных `evt.audit.release` — шаг 7; планы действий с
кнопкой — этап 2; фильтр интернета по адресам — этап 0б.

## Решения

| # | Развилка | Решение | Почему не другое |
|---|---|---|---|
| 83 | Где живёт вахтёр | системный контейнер `<i>-gate` (`alterme.role=system`), подкоманда `alterme-core gate` того же образа ядра (как `docker-proxy`, решение 41). Поднимает надзор ядра рядом с NATS и Postgres; образ берётся по `sha256` контейнера `<i>-core`. Своя SQLite `/data/gate.db` на томе `<i>-gate`, файлы запуска — в `<i>-instances` с `Subpath: "gate"` только на чтение (`/run/alterme`). Песочница: `nonroot`, корень на чтение, `CapDrop: ALL`, `no-new-privileges`, только внутренняя сеть `<i>` (без интернета), 128 МБ. Вид `access` из схемы манифеста убирается | в процессе ядра — остановка или обновление ядра за 5 минут останавливает выдачу пропусков и нарушает инвариант «ядро вне пути данных»; модуль из каталога — корень доверия обновлялся бы из каталога, экран установки без установленного вахтёра не знает сфер, Python добавляет 50 МБ |
| 84 | Учётка вахтёра и права на шине | у вахтёра своя учётка NATS `gate` в `ALTERME` с точными правами (не `>`): подписка на `rpc.gate.v1.keys`, `pass.issue`, `pass.service`, `places.list` (в группе `gate.v1`), служебные методы управления от ядра (`rpc.gate.v1.admin.*`), `_INBOX.gate.>`, `sys.gate.>`; публикация — `allow_responses`, `sys.gate.>`, `evt.audit.pass.v1.gate`, `rpc.core.v1.instances.list` и `sys.<экземпляр>.canary` только для установленных `data.owner: true`. Права модулей к `gate.v1` строит ядро без `uses.rpc`: всем — `rpc.gate.v1.keys`; `data.access: pass` — `pass.issue` и `places.list`; `service` — `pass.service`; дающим `channel.v1` — `places.list`. `gate.v1` в `uses.rpc` — ошибка манифеста; имя экземпляра `gate` занято | давать вахтёру права `>` — лишнее; требовать `uses.rpc: gate.v1` — вахтёр не экземпляр каталога, и забытая строка ломает проверку пропусков |
| 85 | Подлинность запроса | `ce-source` сверяется с адресом ответа `_INBOX.<ce-source>.` (как в SDK, решение 74); не совпало — ответа нет, отказ в журнал | без сверки модуль попросил бы пропуск от имени помощника места |
| 86 | Связь ядра и вахтёра | только через NATS. Вахтёр держит в `gate.db` кеш экземпляров (`name`, `data_access`, `data_owner`, `is_channel`, `acts`, `running`). При старте запрашивает `rpc.core.v1.instances.list` (доступно только учётке `gate`); при установке, изменении, старте/стопе и удалении ядро шлёт `rpc.gate.v1.admin.sync-instances`. При остановленном ядре вахтёр работает по своему кешу | общая SQLite или чтение Docker из вахтёра ломают изоляцию; синхронный опрос ядра на каждый `pass.issue` вернул бы ядро на путь данных |
| 87 | Прокси страниц и подпись запросов | ядро слушает второй HTTPS-порт `--ui-listen :8444` (тот же сертификат) — отдельный origin от `:8443` ([вход и оболочка](core-login.md)). Браузер шлёт `__Host-alterme_session` на тот же хост; ядро проверяет сессию, вырезает `Cookie` и `Set-Cookie` и подписывает запрос к `<i>-gate:8080` заголовками `X-AlterMe-Account`, `X-AlterMe-Role`, `X-AlterMe-Time`, `X-AlterMe-Sig` (HMAC-SHA256 уникальным 32-байтным `proxy.key` из `/run/alterme/proxy.key`, окно ±60 с; решение 72). Путь `/ui/gate/`; на шаге 7 тот же прокси обслужит `/ui/<экземпляр>/` модулей с `manifest.ui`. В меню ядра пункт «Доступ» открывает `/ui/gate/` на порту `--ui-listen` | на том же origin `:8443` скрипт страницы модуля мог бы вызывать API ядра; `iframe sandbox` без `allow-same-origin` ломает обычные `fetch` из-за `Origin: null` и требует нестандартных токенов в каждом модуле; без подписи любой контейнер внутренней сети `<i>` обошёл бы вход ядра |
| 88 | Сферы | id `[a-z0-9]+(-[a-z0-9]+)*` до 24 знаков и название; миграция `gate.db` создаёт `work`, `personal`, `family`; id не меняется; удалить можно только сферу, которой нет ни в чьих правах, местах и служебном доступе | свободное удаление молча прячет записи с этой сферой навсегда; смена id ломает метки на записях в модулях |
| 89 | Участники | id `m_<имя>`, имя, сферы чтения и записи, действия, аккаунты в каналах (экземпляр канала + id аккаунта); миграция `gate.db` создаёт владельца `m_owner` со всеми тремя стартовыми сферами, удалить его нельзя; действия — из объявленных установленными модулями, никому не даются сами, владельцу тоже | участник как учётка входа — пароли и сессии людям, которым до атласа нечего делать в вебе; «владельцу все действия» — новый модуль с бронью сразу действует от его имени |
| 90 | Места | id `pl_<имя>`, название, канал (экземпляр, который даёт `channel.v1`), адрес в канале (уникален в канале), обслуживающий экземпляр (`data.access: pass`), сферы записи, участники; в 0а места заводит оператор вручную | регистрацию каналом (`place-seen`) сейчас нечем проверить без реального канала |
| 91 | Правила выдачи | `pass.issue {place, member}`: `ce-source` — обслуживающий места, участник в месте; `read` — пересечение чтения всех участников места, `write` — сферы записи места ∩ запись автора, `acts` — действия автора. `pass.service`: экземпляр с `data.access: service`, `read` = `write` = выбранные оператором сферы, без действий; сфер нет — отказ. Срок — 5 минут. Отказ — `denied` без причины, причина — в журнал | ответ с причиной раскрывает модулю существование места или участника |
| 92 | Служебные сферы | на экране установки `data.access: service` ядро запрашивает список сфер (`rpc.gate.v1.admin.spheres`) и сохраняет выбор галочками (`rpc.gate.v1.admin.service-set`), по умолчанию ни одной; меняются на странице экземпляра в ядре, действуют через 5 минут; в `rights_sha256` не входят, на экране согласия видны | это выбор оператора, а не право из манифеста: хеш менялся бы от галочки, а не от модуля |
| 93 | Ключ подписи | Ed25519 в `/data/gate.db` на томе `<i>-gate` (попадает в снимок установки на шаге 8); `kid` — отпечаток JWK по RFC 7638; первый ключ вахтёр создаёт при старте, если ключей нет; смена по кнопке на странице вахтёра: плановая — старый ключ в ответе `keys` ещё 10 минут, срочная — старый убран сразу; автоматической смены нет | файл вне базы — второе место хранения вне транзакции; смена по расписанию не спасает при утечке диска |
| 94 | Журнал выдач | каждая выдача и отказ — строка `pass_log` в `gate.db` на 90 дней; выдачи — ещё и событие `evt.audit.pass.v1.gate` (поток `AUDIT_PASS_V1` создаёт ядро по правилам шага 5); просмотр — на странице вахтёра | только событие — странице пришлось бы читать поток ради списка; только таблица — модуль аудита не узнает о выдачах; без отказов не видно модуля, который просит чужое |
| 95 | Живая канарейка | поле манифеста `data.owner: true` (хранит записи со сферами); SDK такому модулю требует `@app.canary` и отвечает на `sys.<экземпляр>.canary`. Раз в сутки (и через 10 мин после старта, и по кнопке) вахтёр для каждой сферы `s` выпускает пропуск `kind: canary`, `sub: gate`, `bearer: gate`, `read: [s]` и опрашивает каждого запущенного владельца данных; запись вне `s` — `leak`, нет ответа 10 с — `silent`, иначе `ok`. Итог вахтёр шлёт в пульсе `sys.gate.health` (проверка `canary`), а ядро показывает карточку `gate` в «Здоровье» (`leak` — красный, `silent` — жёлтый) и пишет тревоги в `component_events` | «самая узкая сфера» в контракте не определена; опрос обычных методов чтения у каждого модуля разный; `sys.gate.health` использует уже готовый механизм пульсов |
| 96 | Удаление | при удалении экземпляра ядро синхронизирует список с вахтёром: места как канала удаляются, как обслуживающего — остаются без обслуживающего (выдачи нет до новой привязки), служебные сферы удаляются; экран удаления ядра показывает затронутые места (через `rpc.gate.v1.admin.instance-usage`). Участник при удалении выходит из всех мест | каскад на места помощника терял бы настройку места при переустановке помощника |
| 97 | Приёмка | расширение сценария шага 5: проба становится помощником и владельцем данных; проверяются выдача и отказы, канарейка (`ok` и `leak`), срочная смена ключа, прокси `:8444` (с сессией — 200, без — 401, `Cookie` не доходит до `gate`, прямой запрос в `<i>-gate:8080` без подписи — 403), и независимость от ядра (остановка `<i>-core` не мешает `probe-a` получить пропуск и `probe-b` его проверить) | без проверки утечки молчащая канарейка прошла бы приёмку; без остановки ядра не проверен главный инвариант решения 83 |

## Устройство установки

К объектам [шага 3](core-system.md#устройство-установки) и
[шага 5](core-instances.md#устройство-установки) добавляются:

| Что | Имя | Кто создаёт | Кто видит |
|---|---|---|---|
| контейнер вахтёра | `<i>-gate` (`alterme.role=system`) | ядро | — |
| данные вахтёра | том `<i>-gate` → `/data` (`/data/gate.db`) | ядро | вахтёр |
| файлы запуска вахтёра | `<i>-instances`, `Subpath: "gate"` → `/run/alterme` | ядро | ядро, вахтёр (только чтение) |
| учётка NATS | `gate` в `ALTERME` | ядро | вахтёр |
| поток аудита | `AUDIT_PASS_V1` (`evt.audit.pass.v1.*`) | ядро | NATS, подписчики |
| порт прокси страниц | `--ui-listen :8444` (TLS) | ядро | браузер → ядро → `<i>-gate:8080` |

Файлы в `/run/alterme/instances/gate/` (права `0444`, каталог `0755`, как у
модулей):

| Файл | Что |
|---|---|
| `gate.json` | `{"nats_url": "nats://<i>-nats:4222", "listen": ":8080", "core_nkey": "<открытый NKey ядра>"}` |
| `nats.creds` | seed `SU…` учётки `gate` |
| `proxy.key` | 32 случайных байта в base64url для проверки подписи прокси |

Образ контейнера `<i>-gate` ядро берёт из `Image` контейнера `<i>-core` по
`sha256` (через `ContainerInspect` своего контейнера), чтобы версия и хеш
совпадали с ядром без отдельной сборки и публикации. В `tools/dev-up.sh`
добавляется проброс второго порта ядра (`ui_port`, по умолчанию `8444`).

## Шина

Интерфейс `gate.v1`, схемы — `contracts/gate/v1/`. Отвечает `<i>-gate` учёткой
`gate`; `ce-source` событий — `alterme://gate`.

### Публичные методы `rpc.gate.v1.*`

| Запрос | Тело | Ответ |
|---|---|---|
| `rpc.gate.v1.keys` | — | JWKS ([пропуск](contracts/pass.md#как-проверяется)) |
| `rpc.gate.v1.pass.issue` | `{place, member}` | `{pass, exp, read, write, acts}` |
| `rpc.gate.v1.pass.service` | `{}` | `{pass, exp, read, write, acts}` |
| `rpc.gate.v1.places.list` | `{}` | `{places: [{id, title, channel, address, assistant, read, write, members: [{id, name, accounts}]}]}` |
| `rpc.gate.v1.pass.press` | `{place, member, executor, act?}` | `{pass, exp}` — [пропуск нажатия](contracts/pass.md#пропуск-нажатия) |
| `rpc.gate.v1.routes.list` | `{}` | `{places: [{id, channel, read, write, members: [{id, read, write}]}]}` |

- Сферы и действия в ответе повторяют пропуск: помощник по ним отбирает
  инструменты ([инструменты](contracts/tools.md)), не разбирая JWT.
- `places.list` отдаёт места, где спрашивающий — канал или обслуживающий;
  `read` места — пересечение чтения участников, им канал проверяет
  `ce-alterspheres`; аккаунты — только в этом канале. Канал держит ответ в кеше
  минуту.
- `pass.press` (решение 125) — только каналу места (`ce-source` = канал места),
  участник в месте, `executor` установлен, `act` есть у участника. `read` пуст,
  `write` — как у пропуска участника в этом месте, срок 60 секунд.
- `routes.list` (решение 125) — для выдачи: все места без названий, адресов
  и аккаунтов. Доступ — только экземплярам с `kind: delivery` в манифесте.
  Выдача держит ответ в кеше минуту.
- Права на оба метода выводятся из манифеста, как у остальных методов вахтёра:
  `pass.press` — каналу, который использует `button.v1`, `routes.list` — выдаче.
  Владелец видит их строками согласия при установке.
- Пропуск: `jti` — ULID, `iat` — сейчас, `exp` — `iat` + 300, остальное — по
  [контракту](contracts/pass.md#формат).
- Поток `AUDIT_PASS_V1` ядро создаёт при старте, хранение — как у потоков событий
  (решение 76).

### Служебные методы и синхронизация

| Запрос | Кто вызывает | Что делает |
|---|---|---|
| `rpc.core.v1.instances.list` | только учётка `gate` | отдаёт список установленных экземпляров (`name`, `data_access`, `data_owner`, `is_channel`, `acts`, `running`) |
| `rpc.gate.v1.admin.sync-instances` | только учётка `core` | обновляет кеш экземпляров в `gate.db`, удаляет места удалённых каналов, чистит ушедших обслуживающих и служебные сферы |
| `rpc.gate.v1.admin.spheres` | только учётка `core` | возвращает список сфер для экрана установки |
| `rpc.gate.v1.admin.service-get` | только учётка `core` | возвращает служебные сферы экземпляра |
| `rpc.gate.v1.admin.service-set` | только учётка `core` | задаёт служебные сферы экземпляра |
| `rpc.gate.v1.admin.instance-usage` | только учётка `core` | возвращает места, где экземпляр является каналом или обслуживающим |
| `rpc.gate.v1.admin.status` | только учётка `core` | сводка: `kid`, выдачи и отказы за сутки, итог последней канарейки |

### Привязка пропуска к экземпляру (шаг 7)

В списке экземпляров ядро передаёт открытые пользовательские NKey.
Вахтёр сохраняет их в кеше. Без ключа предъявителя выдача пропуска участника
или службы запрещена. Подтверждение владения ключом описано в
[контракте шины](contracts/bus.md).

Ядро подписывает своим NKey запросы `admin.sync-instances`, `admin.service-set`
и ответы на `instances.list`. Вахтёр проверяет подпись по `core_nkey` из
смонтированного файла, адрес, тип операции, время (±30 с) и хеш тела.
У ответа подпись также связывает адрес ответа с идентификатором запроса.

### Канарейка и пульс

**Канарейка** — `sys.<экземпляр>.canary`, публикует только учётка `gate`:

```json
{"pass": "<jwt с read: [\"family\"], kind: canary, bearer: gate>", "foreign": ["work", "personal"]}
```

Ответ — `{"released": [["family"], ["family"]]}`: сферы до 100 записей с
метками `foreign`, которые модуль отдал бы по этому пропуску, без содержимого.
Пусто — хорошо. Ждём 10 секунд.

**Пульс** — `sys.gate.health` раз в 30 секунд в формате `manifest.md`:
проверки `keys` (есть действующий ключ подписи) и `canary` (статус и сводка
последнего прогона).

## Прокси страниц в ядре

- Ядро поднимает второй HTTPS-сервер на `--ui-listen` (по умолчанию `:8444`) с
  тем же TLS-сертификатом, что основной порт `:8443` — это отдельный origin.
- Маршрут `/ui/gate/` (и `/ui/gate/...`) проксируется в `http://<i>-gate:8080/...`
  со срезанием префикса `/ui/gate`; веб вахтёра использует относительные пути
  `./api/...`. На шаге 7 тем же прокси пойдут `/ui/<экземпляр>/`.
- Ядро проверяет сессию `__Host-alterme_session` (роль `owner`; без сессии —
  `401` на API или редирект на `https://<host>:<core-port>/login`).
- Прокси вырезает входящие `Cookie` и `X-AlterMe-*`, а также исходящий
  `Set-Cookie`.
- К запросу к `<i>-gate:8080` добавляются заголовки:
  - `X-AlterMe-Account`: логин учётной записи;
  - `X-AlterMe-Role`: `owner`;
  - `X-AlterMe-Time`: unix-секунды;
  - `X-AlterMe-Sig`: `hex(HMAC-SHA256(proxy.key, method + "\n" + path + "\n" + account + "\n" + role + "\n" + time))`.
- Контейнер вахтёра проверяет `X-AlterMe-Sig` по `/run/alterme/proxy.key` и
  окно времени `|now - time| <= 60s`. Отсутствующая, неверная или просроченная
  подпись → `403`.
- Ключ `proxy.key` хранится в SQLite ядра через `component_secrets` с именем
  `gate.proxy_key` — отдельная таблица и миграция ядра не нужны.

## SQLite вахтёра

Файл `/data/gate.db` на томе `<i>-gate`. Миграции — внутри пакета вахтёра по
той же схеме `PRAGMA user_version`, что в ядре.

```sql
-- 0001_gate.sql
CREATE TABLE gate_keys (
  kid          TEXT PRIMARY KEY,               -- отпечаток RFC 7638
  private_key  BLOB NOT NULL,                  -- seed Ed25519
  created_at   INTEGER NOT NULL,
  retire_at    INTEGER                         -- NULL — подписывает; иначе виден до срока
);

CREATE TABLE spheres (
  id          TEXT PRIMARY KEY,
  title       TEXT NOT NULL,
  created_at  INTEGER NOT NULL
);

CREATE TABLE members (
  id          TEXT PRIMARY KEY,                -- m_…
  name        TEXT NOT NULL,
  is_owner    INTEGER NOT NULL DEFAULT 0 CHECK (is_owner IN (0, 1)),
  acts        TEXT NOT NULL DEFAULT '[]',      -- JSON-массив
  created_at  INTEGER NOT NULL
);
CREATE UNIQUE INDEX members_one_owner ON members (is_owner) WHERE is_owner = 1;

CREATE TABLE member_spheres (
  member  TEXT NOT NULL REFERENCES members (id) ON DELETE CASCADE,
  sphere  TEXT NOT NULL REFERENCES spheres (id),
  mode    TEXT NOT NULL CHECK (mode IN ('read', 'write')),
  PRIMARY KEY (member, sphere, mode)
);

CREATE TABLE member_accounts (
  member   TEXT NOT NULL REFERENCES members (id) ON DELETE CASCADE,
  channel  TEXT NOT NULL,
  account  TEXT NOT NULL,
  PRIMARY KEY (channel, account)
);

CREATE TABLE places (
  id         TEXT PRIMARY KEY,                 -- pl_…
  title      TEXT NOT NULL,
  channel    TEXT NOT NULL,
  address    TEXT NOT NULL,
  assistant  TEXT,
  created_at INTEGER NOT NULL,
  UNIQUE (channel, address)
);

CREATE TABLE place_spheres (                   -- сферы записи места
  place   TEXT NOT NULL REFERENCES places (id) ON DELETE CASCADE,
  sphere  TEXT NOT NULL REFERENCES spheres (id),
  PRIMARY KEY (place, sphere)
);

CREATE TABLE place_members (
  place   TEXT NOT NULL REFERENCES places (id) ON DELETE CASCADE,
  member  TEXT NOT NULL REFERENCES members (id) ON DELETE CASCADE,
  PRIMARY KEY (place, member)
);

CREATE TABLE service_spheres (
  instance  TEXT NOT NULL,
  sphere    TEXT NOT NULL REFERENCES spheres (id),
  PRIMARY KEY (instance, sphere)
);

CREATE TABLE instances_cache (
  name         TEXT PRIMARY KEY,
  data_access  TEXT NOT NULL CHECK (data_access IN ('none', 'pass', 'service')),
  data_owner   INTEGER NOT NULL DEFAULT 0 CHECK (data_owner IN (0, 1)),
  is_channel   INTEGER NOT NULL DEFAULT 0 CHECK (is_channel IN (0, 1)),
  acts         TEXT NOT NULL DEFAULT '[]',
  running      INTEGER NOT NULL DEFAULT 0 CHECK (running IN (0, 1)),
  nkey         TEXT NOT NULL DEFAULT '',
  updated_at   INTEGER NOT NULL
);

CREATE TABLE pass_log (
  id       INTEGER PRIMARY KEY,
  at       INTEGER NOT NULL,
  kind     TEXT NOT NULL CHECK (kind IN ('member', 'service', 'canary')),
  source   TEXT NOT NULL,                      -- ce-source запроса
  member   TEXT NOT NULL DEFAULT '',
  place    TEXT NOT NULL DEFAULT '',
  result   TEXT NOT NULL CHECK (result IN ('issued', 'denied')),
  reason   TEXT NOT NULL DEFAULT '',           -- только у отказа
  jti      TEXT NOT NULL DEFAULT '',
  read     TEXT NOT NULL DEFAULT '',           -- сферы через запятую
  write    TEXT NOT NULL DEFAULT '',
  acts     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX pass_log_at ON pass_log (at);
```

`REFERENCES spheres` без каскада и есть запрет удалить используемую сферу.
Миграция создаёт три стартовые сферы (`work`, `personal`, `family`) и участника
`m_owner` (`is_owner = 1`) с правами чтения и записи на все три. Первый ключ
подписи вахтёр создаёт при старте, если ключей нет.

## API и веб

### Ядро (`:8443`, под входом владельца)

- `GET /api/core` возвращает `ui_port`, чтобы веб ядра строил ссылку на
  `https://<host>:<ui_port>/ui/gate/` (в меню ядра пункт «Доступ» ведёт туда).
- `GET /api/catalog/{id}/{version}` для `data.access: service` запрашивает
  список сфер у вахтёра (`rpc.gate.v1.admin.spheres`).
- `POST /api/instances` принимает `service_spheres` и после установки передаёт
  их вахтёру (`rpc.gate.v1.admin.service-set`).
- `GET /api/instances/{name}` возвращает `service_spheres` и затронутые места
  (через вахтёра, если он доступен).
- `PUT /api/instances/{name}/service-spheres` → `rpc.gate.v1.admin.service-set`.
- `GET /api/components` включает `gate` со статусом, проверкой канарейки из
  пульса и сводкой (`kid`, выдачи/отказы за сутки, канарейка).

**«Каталог» → установка** модуля с `data.access: service` — галочки сфер.
**«Модули» → экземпляр** — служебные сферы и места, где он канал или
обслуживающий; экран удаления перечисляет затронутые места. **«Здоровье»** —
карточка компонента `gate`: ключ, выдачи и отказы за сутки, последняя канарейка.

### Страница вахтёра (`:8444/ui/gate/`, через прокси ядра)

Свой HTTP API с относительными путями `./api/...`:

| Метод | Путь | Что |
|---|---|---|
| GET, POST | `./api/spheres` | список; `{id, title}` |
| PUT, DELETE | `./api/spheres/{id}` | `{title}`; удалить — `409`, если используется, с перечнем где |
| GET, POST | `./api/members` | список; `{id, name, read, write, acts, accounts}` |
| GET, PUT, DELETE | `./api/members/{id}` | то же; владельца удалить нельзя |
| GET, POST | `./api/places` | список; `{id, title, channel, address, assistant, write, members}` |
| GET, PUT, DELETE | `./api/places/{id}` | то же плюс вычисленное `read` |
| GET | `./api/acts` | действия, объявленные установленными модулями |
| GET | `./api/keys` | `kid`, создан, до какого срока виден |
| POST | `./api/keys/rotate` | `{urgent}` |
| GET | `./api/log?source=&result=&before=` | по 100 строк |
| POST | `./api/canary` | прогнать сейчас |
| GET | `./api/status` | сводка для шапки и «Здоровья» |

Встроенная страница (отдельная точка входа Vite в `core/web` в общей палитре
[architecture.html](architecture.html), без дублирования стилей, вшивается в
`internal/gateui` бинарника `alterme-core`): вкладки «Сферы», «Участники»,
«Места», «Ключ», «Журнал», кнопка «Прогнать канарейку» и ссылка «← В AlterMe»
обратно на порт ядра. В месте при выборе участников сразу видно, какое чтение
получится.

## Живая канарейка

1. Раз в 24 часа от прошлого прогона, после старта вахтёра — через 10 минут; по
   кнопке.
2. Владельцы данных — запущенные экземпляры с `data.owner: true` в
   `instances_cache`; нет таких — итог «нечего проверять».
3. Для каждой сферы `s` и каждого владельца: пропуск `kind: canary`,
   `sub: gate`, `bearer: gate`, `read: [s]`, без `write` и `acts`; запрос на
   `sys.<экземпляр>.canary` с `foreign` — остальными сферами.
4. Запись со сферой вне `s` — `leak`; нет ответа за 10 с — `silent`; иначе `ok`.
5. Итог уходит в пульсе `sys.gate.health` (проверка `canary`), а ядро
   фиксирует смену/тревогу в `component_events` с `component = gate` (виды
   `canary_ok`, `canary_leak`, `canary_silent`) и показывает в «Здоровье»:
   `leak` — красный, `silent` — жёлтый.

`kind: canary` — третье значение поля пропуска: его видно в журнале владельца
данных, и модуль не спутает его со служебным.

## Изменения контрактов и SDK

- [Пропуск](contracts/pass.md): `kind: canary`; живая канарейка — по каждой
  сфере с `bearer: gate`; выдачи и отказы — в журнале вахтёра, событие — на
  выдачу; ответ `pass.issue` и `pass.service` несёт сферы и действия; ключ и
  сферы живут в контейнере вахтёра.
- [Манифест](contracts/manifest.md) и схема: `data.owner`; права к `gate.v1` —
  по `data.access` и `channel.v1`, в `uses.rpc` нельзя; вида `access` нет;
  имя `gate` занято.
- [Выдача и каналы](contracts/delivery.md): `places.list` вместо `places.get`.
- [Вход и оболочка](core-login.md) и [экземпляры](core-instances.md): прокси
  страниц на отдельном origin (`--ui-listen :8444`) запускается в шаге 6 для
  вахтёра; в шаге 7 к нему подключаются модули с `manifest.ui`.
- SDK: `await app.passes.issue(place, member)` и `await app.passes.service()` —
  второй держит пропуск до `exp` − 30 с; `@app.canary` — функция
  `(pass, foreign) → list[list[str]]`; без неё модуль с `data.owner: true` не
  стартует; `kind: canary` в проверке пропуска.

## Устройство кода

| Пакет | Что |
|---|---|
| `internal/gate` | SQLite `/data/gate.db`, правила выдачи, ключи и JWKS, обработчики `rpc.gate.v1.*`, кеш экземпляров, журнал, живая канарейка, HTTP-сервер с проверкой HMAC |
| `internal/gateui` | встроенная статика страницы вахтёра |
| `internal/uiproxy` | HTTPS-сервер `--ui-listen`, проверка сессии, срез cookie, подпись запросов по `proxy.key` |
| `internal/system` | компонент `Gate` рядом с `NATS` и `Postgres`, файлы `/run/alterme/instances/gate/`, приём пульса `sys.gate.health` |
| `internal/natsconf` | учётка `gate` и права на шине, права модулей к `gate.v1` |
| `internal/manifest` | права к вахтёру, `data.owner`, запрет `uses.rpc: gate.v1`, отказ от вида `access`, текст согласия |
| `internal/instances` | служебные сферы при установке, `rpc.core.v1.instances.list`, синхронизация и проверка мест при удалении |
| `internal/server` | `ui_port` в `/api/core`, служебные сферы в каталоге/экземплярах, сводка `gate` в компонентах |
| `core/web` | пункт «Доступ» на `:8444`, галочки сфер, места на странице экземпляра, карточка `gate` в «Здоровье», точка входа страницы вахтёра |
| `sdk/python` | `app.passes.issue` / `service`, `@app.canary`, `kind: canary` |

JWT подписывается `crypto/ed25519` и `encoding/json` — без библиотеки JWT:
формат закреплён, разбирать чужие токены вахтёру не нужно.

## Проверки

**Юнит-тесты Go:** таблица правил выдачи — участник не в месте, чужой
обслуживающий, место без обслуживающего, пересечение чтения, сферы записи,
действия автора, служебный без сфер, не тот `data.access`, чужой `ce-source`;
работа по кешу при недоступном ядре; JWKS и `kid`; плановая и срочная смена;
удаление используемой сферы; каскады удаления; права `gate` и модулей — в
эталонном `nats.conf`; прокси `:8444` — срез `Cookie`/`Set-Cookie`, проверка
HMAC и окна ±60 с.

**Тесты SDK:** пропуск, подписанный вахтёром, проходит проверку SDK — образцы
JWT из теста Go лежат в `core/internal/gate/testdata` и читаются тестами SDK;
`@app.canary` и отказ старта без неё.

**Интеграционные Go-тесты** (`-tags docker`): модуль без `data.access: pass` не
публикует `rpc.gate.v1.pass.issue`; ответ вахтёра уходит только в `_INBOX`
спрашивающего; `gate` поднимается как системный контейнер без интернета, не
root, с корнем на чтение.

**Приёмка** — к сценарию шага 5:

1. `probe-a` — `data.access: pass`, `probe-b` — `data.owner: true`,
   `data.access: service`, даёт `channel.v1`, настройка `leak`;
2. прокси `:8444/ui/gate/` с сессией отдаёт `200`, без сессии — `401`, `Cookie`
   не доходит до `gate`, прямой запрос в `<i>-gate:8080` без подписи — `403`;
3. через API вахтёра: сфера `kids`, участники «Алиса» (`family`) и «Боб»
   (`family`, `work`), место `pl_test` — канал `probe-b`, обслуживающий
   `probe-a`, оба участника; служебные сферы `probe-b` — `work`;
4. проба проверяет и отдаёт в пульсе: пропуск Боба в `pl_test` —
   `read: [family]`; пропуск в чужом месте, служебный у `probe-a` — отказ;
   пропуск `probe-a` у `probe-b` проходит проверку SDK; служебный у `probe-b` —
   `read: [work]`;
5. остановка `<i>-core` не мешает `probe-a` получить пропуск у `<i>-gate`, а
   `probe-b` его проверить; после старта `<i>-core` система возвращается в норму;
6. канарейка по кнопке — `ok` в `sys.gate.health` и «Здоровье»; `leak: true` —
   `leak` в «Здоровье»;
7. срочная смена ключа — старый пропуск `probe-b` отвергает в пределах минуты.

**Локально перед PR:** как в [шаге 5](core-instances.md#проверки), плюс
проброс `:8444` в `tools/dev-up.sh`.
