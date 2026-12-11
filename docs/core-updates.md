# Ядро: обновления, откат, мёртвые письма и снимок установки

Статус: **решения 105–114 приняты 11.12.2026.** Шаг 8 [плана этапа 0](plan-stage0.md).
Опирается на [ядро](core.md), [вход и оболочку](core-login.md),
[системные компоненты](core-system.md), [экземпляры](core-instances.md),
[вахтёра](core-gate.md), [шину](contracts/bus.md) и [пробный блокнот](demo.md).
Сводка решений — в [architecture.html](architecture.html).

**Готово, когда** в CI проходит сквозной сценарий: `demo` `1.0 → 1.1 → 2.0` с
повторным согласием и откатом с данными; мёртвые письма видны без содержимого,
повторяются и отбрасываются; снимок установки шифруется, отклоняет неверный пароль
сразу и поднимает чистую установку с работающими вахтёром, `demo` и сигналом
`sys.<экземпляр>.restored`.

**Не входит:** подпись индекса каталога cosign и автоматические обновления
младших версий с автооткатом (этап 0б); загрузка снимков в облако; перешифровка
старых снимков при смене пароля снимков.

## Решения

| # | Развилка | Решение | Почему не другое |
|---|---|---|---|
| 105 | Копирование томов и дампы Postgres | одноразовые вспомогательные контейнеры на закреплённом образе `PostgresImage` (`alterme.role=system`): `tar --numeric-owner` без сети для томов и `pg_dump -Fc` / `pg_restore` во внутренней сети `<i>` через `/run/alterme/postgres` только на чтение | открытие `exec` или `PUT/GET archive` на рабочие контейнеры ослабило бы модель угроз `docker-proxy` |
| 106 | Где лежат бэкапы и снимки | отдельный том `<i>-backups` → `/backups` в `<i>-core` (`updates/`, `snapshots/`, временные `work-<ulid>`). Помощнику монтируется только его `work-<ulid>` через `Subpath` (односегментное имя по текущим правилам прокси) | хранение в `<i>-core` требовало бы монтировать том с `core.db` и TLS-ключом во вспомогательные контейнеры |
| 107 | Согласованность при копии | чистая остановка контейнера по одному экземпляру (grace 35 с) перед снятием дампа БД и тома, затем запуск обратно; для `core.db` — онлайновый `VACUUM INTO`; учитывается `manifest.backup` | `docker pause` замораживает процесс со сбросом буферов на диск на авось и требует лишнего права в прокси |
| 108 | Обновление экземпляра и повторное согласие | обновление только на версию строго выше по semver; образ скачивается и `/alterme/manifest.yaml` сверяется до остановки контейнера; если права расширились или выросла мажорная версия — UI показывает diff прав и требует нового `rights_sha256` (`409` при старом) | требование полного экрана согласия при сужении прав мешает, а даунгрейд через обновление ломает данные (для возврата есть откат) |
| 109 | Точки отката | перед каждым обновлением сохраняется точка (`version`, манифест, `config`, `secrets`, `rights_sha256`, служебные сферы вахтёра, дамп БД и `tar.gz` тома); хранятся до 3 последних точек на экземпляр, чистятся при удалении | одна точка отката не позволяет вернуться с `2.0` на `1.0` после промежуточной `1.1` |
| 110 | Мёртвые письма (DLQ) | ядро подписывается на `$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES.>`, достаёт исходное сообщение и пишет в `DEAD_LETTER` с `Nats-Msg-Id: dl-<ce-id>-<consumer>`; повтор перепубликует на исходный `alter-dl-subject` без `alter-dl-*` с новым ULID в `Nats-Msg-Id` (контракт шины требует чистый ULID) и удаляет из `DEAD_LETTER`; отброс удаляет из потока; в UI только метаданные без тела | адресный `sys.<экземпляр>.redeliver` меняет контракт и SDK, а показ тела нарушает принцип «ядро не читает данные пользователя» |
| 111 | Формат и шифрование снимка | `filippo.io/age`; внешний несжатый `tar` (`alterme-snapshot-<YYYYMMDD-HHMMSSZ>.tar`) с `meta.json` (`format`, `created_at`, `kdf`, `public_key`, `age_recipient` без имён экземпляров) и `payload.tar.gz.age` (`snapshot.json`, `core.db`, том `gate`, дампы `mod_*`, тома модулей; без `tls/`) | собственный двоичный заголовок мешает расшифровать `payload.tar.gz.age` стандартной утилитой `age` |
| 112 | Расписание, ротация и смена пароля | суточный автоснимок (по умолчанию в `03:00` UTC, настраивается), хранение до 7 снимков (настраивается); глобальная блокировка обслуживания (`409 busy`); смена пароля снимков требует пароль входа и новый пароль снимков, старые архивы помечаются «прежний ключ» | перешифровка старых снимков невозможна без старого пароля, которого ядро не хранит |
| 113 | Восстановление и `restored` | подкоманда `alterme-core restore --file …` (пароль через stdin или `--password-file`) + `tools/dev-restore.sh`; отказ при уже зарегистрированном владельце; мгновенная проверка пароля по `meta.json`; очистка `sessions`; `pending_restored = 1` у готовых экземпляров → `sys.<экземпляр>.restored` с повтором до ответа | загрузка гигабайтных снимков через веб-форму упирается в таймауты и память браузера |
| 114 | Сквозная приёмка шага 8 | `demo` проходит `1.0 → 1.1 → 2.0` с проверкой согласия и откат к `1.1`. Далее проверяются DLQ, снимок, отказ при занятом имени и неверном пароле, чистое восстановление `alterme-restore-<id>` со входом, вахтёром, `demo` и `sys.probe-a.restored` | без сквозного прогона на реальных контейнерах легко упустить сбой прав `pg_restore`, томов или `nats.conf` |

## Устройство тома `/backups`

Том `<i>-backups` монтируется в `<i>-core` по пути `/backups`:

```
/backups/
  updates/<экземпляр>/<ulid>/
    db.dump
    volume.tar.gz
  snapshots/
    alterme-snapshot-20261211-030000Z.tar
  work-<ulid>/
```

Одноразовые вспомогательные контейнеры на образе `PostgresImage` получают только
каталог `work-<ulid>` через `VolumeOptions.Subpath` (строчные буквы и цифры).
В `docker-proxy` не добавляется ни `exec`, ни произвольный `archive`, ни доступ
к `core.db` или готовым архивам.

## Обновление и откат

### Состояние и блокировка

- Глобальная блокировка обслуживания (`OpLock`) гарантирует, что обновление,
  откат или снимок выполняются строго по одному; параллельный запрос получает
  `409 busy`.
- В таблице `instances` добавляются поля `op` (`'' | 'updating' | 'rolling_back'`)
  и `pending_restored` (`0 | 1`). При рестарте ядра незавершённый `op` сбрасывается
  в `''` с записью в журнал компонентов.

### Обновление (`POST /api/instances/{name}/update`)

1. Проверка: фаза `ready`, `op == ''`, целевая версия есть в каталоге и строго
   больше текущей по semver.
2. Сравнение прав (`DiffRights`): если добавились новые строки согласия или
   выросла мажорная версия, требуется `rights_sha256` новой версии (иначе
   `409 rights_changed`).
3. Проверка настроек и секретов (новые обязательные поля без умолчаний и новые
   секреты должны быть заполнены); ответ `202`.
4. В фоне: скачивание нового образа и сверка `/alterme/manifest.yaml` с каталогом
   **до** остановки текущего контейнера.
5. Остановка контейнера (`Suspend`), сохранение точки отката (манифест, `config`,
   секреты, `rights_sha256`, служебные сферы вахтёра, `db.dump` и `volume.tar.gz`
   по `manifest.backup`). Хранится до 3 точек отката на экземпляр.
6. Применение новой версии: создание новых ресурсов (БД, том, сеть, ключ прокси),
   транзакционное обновление `instances` + `instance_secrets`, пересборка `nats.conf`,
   обновление потребителей, запись `/run/alterme/instances/<имя>/`, запуск нового
   контейнера (`Resume`), синхронизация вахтёра, снятие `op`, событие `updated`.
7. Сбой до запуска новой версии возвращает прежнее состояние в SQLite и поднимает
   прежний контейнер (`update_failed`).

### Откат (`POST /api/instances/{name}/rollback`)

По выбранной точке отката (по умолчанию — последней): `Suspend`, пересоздание и
заливка БД `mod_<имя>` (если `has_db`), распаковка тома (если `has_volume`),
восстановление строки `instances`, `instance_secrets`, служебных сфер вахтёра,
`nats.conf` и потребителей, запись файлов `/run/alterme`, `Resume`, событие
`rolled_back`.

## Мёртвые письма (DLQ)

- Поток `DEAD_LETTER` (`evt.sys.dead-letter.v1.*`, 30 дней, 256 МБ) создаётся ядром
  при подключении к шине.
- Ядро подписывается на `$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES.>`, игнорирует
  потоки `DEAD_LETTER` и `OBJ_*`, извлекает имя экземпляра из потребителя
  `<экземпляр>--<тип>`, читает исходное сообщение и публикует копию в
  `evt.sys.dead-letter.v1.<экземпляр>` с `alter-dl-reason: max_deliveries` и
  `Nats-Msg-Id: dl-<ce-id>-<consumer>`.
- **Список (`GET /api/dead-letters`):** отдаёт только заголовки и метаданные
  (`seq`, `id`, `type`, `source`, `instance`, `time`, `stored_at`, `spheres`,
  `subject`, `stream`, `stream_seq`, `consumer`, `deliveries`, `reason`, `error`),
  **без тела сообщения**.
- **Повтор (`POST /api/dead-letters/{seq}/retry`):** снимает заголовки `alter-dl-*`
  и `Nats-*`, ставит новый ULID в `Nats-Msg-Id`, публикует в `alter-dl-subject`
  с прежними `ce-id` и `ce-source`, затем удаляет письмо из `DEAD_LETTER`.
- **Отброс (`DELETE /api/dead-letters/{seq}`):** удаляет сообщение из `DEAD_LETTER`.

## Снимок установки и восстановление

### Формат архива

Внешний несжатый `tar` с двумя файлами:

1. `meta.json`:
   ```json
   {
     "format": 1,
     "created_at": "2026-12-11T03:00:00Z",
     "kdf": "$argon2id$v=19$m=262144,t=3,p=4$...",
     "public_key": "<base64url>",
     "age_recipient": "age1..."
   }
   ```
2. `payload.tar.gz.age` — поток `age` на ключе `age_recipient`, внутри `tar.gz`:
   - `snapshot.json` (опись, версия ядра, имя установки, список экземпляров);
   - `core/core.db` (из `VACUUM INTO`);
   - `gate/volume.tar.gz` (том `<i>-gate` с `/data/gate.db`);
   - `postgres/<db>.dump` (дампы `mod_*` для экземпляров с `backup: [database]`);
   - `volumes/<имя>.tar.gz` (тома для экземпляров с `backup: [volume]`).

Каталог `/data/tls/` в снимок не входит: новый сервер выпускает свой сертификат.

### Смена пароля снимков

`POST /api/snapshot-password` проверяет текущий пароль входа владельца,
проверяет новый пароль снимков (12–256 символов, не равен паролю входа),
выводит новый ключ X25519 и обновляет таблицу `snapshot_key`. Прежние локальные
снимки остаются зашифрованными старым ключом и в интерфейсе помечаются как
«прежний ключ».

### Восстановление (`alterme-core restore`)

```sh
alterme-core restore --file /restore/snapshot.tar [--password-file /path] \
  [--install alterme] [--data /data] [--run /run/alterme] [--backups /backups] \
  [--docker unix:///run/alterme/proxy/docker.sock]
```

1. Отказ, если в `core.db` уже зарегистрирован владелец.
2. Чтение `meta.json` и быстрая проверка пароля (`CheckSnapshotPassword`) до
   расшифровки полезной нагрузки.
3. Расшифровка `payload.tar.gz.age`, запись `core.db`, очистка таблицы `sessions`,
   сброс незавершённых операций и установка `pending_restored = 1` у готовых
   экземпляров.
4. Подключение контейнера восстановления к внутренней сети `<i>`, запуск
   `<i>-postgres` по паролю суперпользователя из восстановленной базы,
   создание ролей/баз и `pg_restore` для всех `mod_*`.
5. Распаковка тома `<i>-gate` и томов модулей, генерация `nats.conf` и
   файлов `/run/alterme/instances/*`.
6. После последующего запуска `alterme-core serve` ядро поднимает компоненты.
   Перед запуском каждого модуля ядро готовит потоки, потребителей и бакет
   JetStream и применяет права NATS. При ошибке повторяет подготовку на следующем
   цикле сверки. До готовности шины и регистрации модуля ручной запуск возвращает
   `409 busy`.
   Образы модулей в снимок не входят. Если образ отсутствует в Docker, ядро
   скачивает его по адресу и хешу `sha256` из сохранённого манифеста и проверяет
   пользователя образа до запуска. Для этого нужен доступ к исходному реестру.
   Если реестр недоступен, ядро повторяет попытку при следующей сверке.
   После первого пульса каждого готового экземпляра ядро шлёт
   `sys.<экземпляр>.restored` до подтверждения и снимает `pending_restored`.

Скрипт разработки: `tools/dev-restore.sh <образ> <архив> [имя] [порт] [ui-порт]`.
Выберите свободное имя установки и свободные порты. Если имя занято, скрипт
завершится до изменения контейнеров, сетей и томов. После неудачной попытки
ресурсы могут остаться для диагностики. Для повтора выберите новое имя
или сначала проверьте, что остались только ресурсы неудачной попытки.

## SQLite (миграция `0005_updates_snapshots.sql`)

```sql
ALTER TABLE instances ADD COLUMN op TEXT NOT NULL DEFAULT '' CHECK (op IN ('', 'updating', 'rolling_back'));
ALTER TABLE instances ADD COLUMN pending_restored INTEGER NOT NULL DEFAULT 0 CHECK (pending_restored IN (0, 1));

CREATE TABLE instance_backups (
  id              TEXT PRIMARY KEY,
  instance        TEXT NOT NULL REFERENCES instances(name) ON DELETE CASCADE,
  module          TEXT NOT NULL,
  version         TEXT NOT NULL,
  manifest        BLOB NOT NULL,
  config          BLOB NOT NULL,
  secrets         BLOB NOT NULL,
  rights_sha256   TEXT NOT NULL,
  consented_at    INTEGER NOT NULL,
  service_spheres TEXT NOT NULL DEFAULT '[]',
  has_db          INTEGER NOT NULL CHECK (has_db IN (0, 1)),
  has_volume      INTEGER NOT NULL CHECK (has_volume IN (0, 1)),
  size_bytes      INTEGER NOT NULL DEFAULT 0,
  created_at      INTEGER NOT NULL
);

CREATE TABLE snapshot_settings (
  id           INTEGER PRIMARY KEY CHECK (id = 1),
  enabled      INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
  hour_utc     INTEGER NOT NULL DEFAULT 3 CHECK (hour_utc BETWEEN 0 AND 23),
  keep         INTEGER NOT NULL DEFAULT 7 CHECK (keep BETWEEN 1 AND 30),
  last_auto_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE snapshots (
  id              TEXT PRIMARY KEY,
  filename        TEXT NOT NULL UNIQUE,
  kind            TEXT NOT NULL CHECK (kind IN ('manual', 'auto')),
  size_bytes      INTEGER NOT NULL,
  key_fingerprint TEXT NOT NULL,
  created_at      INTEGER NOT NULL
);
```

## API и веб

Все маршруты под входом владельца:

| Метод | Путь | Что |
|---|---|---|
| POST | `/api/snapshot-password` | смена пароля снимков (`{current_password, new_password}`) |
| GET | `/api/instances/{name}/updates` | доступные версии выше текущей, diff прав, `needs_consent` |
| POST | `/api/instances/{name}/update` | запустить обновление (`202`, `409 rights_changed`, `409 busy`) |
| GET | `/api/instances/{name}/backups` | точки отката экземпляра |
| POST | `/api/instances/{name}/rollback` | запустить откат (`202`, `409 busy`) |
| GET | `/api/dead-letters` | список мёртвых писем (метаданные без тела) |
| POST | `/api/dead-letters/{seq}/retry` | перепубликовать и удалить из DLQ |
| DELETE | `/api/dead-letters/{seq}` | отбросить из DLQ |
| GET | `/api/snapshots` | список снимков, настройки, статус, `current_key_fingerprint` |
| POST | `/api/snapshots` | снять снимок сейчас (`202`, `409 busy`) |
| PUT | `/api/snapshots/settings` | расписание и ротация (`{enabled, hour_utc, keep}`) |
| GET | `/api/snapshots/{id}/download` | скачать `.tar` снимка |
| DELETE | `/api/snapshots/{id}` | удалить снимок |

В вебе добавляются: раздел «Мёртвые письма», карточки «Обновление» и
«Точки отката» на странице экземпляра, а также «Снимки установки» и
«Пароль снимков» в «Настройках».

## Проверки

- **Юнит-тесты Go:** semver, diff прав, миграция `0005`, смена пароля снимков,
  формат и совместимость ключей `age` (Bech32 ↔ `filippo.io/age`), ротация
  снимков, обновление/откат и `OpLock`, DLQ без тела, HTTP API.
- **Интеграционные Go-тесты (`-tags docker`):** упаковка/распаковка тома и
  `pg_dump`/`pg_restore` через `docker-proxy`; попадание в `DEAD_LETTER` по
  `$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES.>` и повтор.
- **Тесты веба:** клиент API и валидация смены пароля снимков.
- **Сквозная приёмка (`tools/acceptance/step8.sh`):** обновление `demo`
  `1.0 → 1.1 → 2.0` (`409` и согласие) → откат к `1.1`, мёртвые письма
  (повтор и отброс без тела), снимок установки, отказ при занятом имени
  с проверкой сохранности исходной установки, отказ при неверном пароле и
  чистое восстановление через `tools/dev-restore.sh`. Перед восстановлением
  приёмка удаляет из Docker только образы модулей текущего прогона и проверяет
  их отсутствие по хешам. Затем проверяет загрузку нужных версий, запуск
  без перезапусков, заметку с вложением и `sys.probe-a.restored`.
