#!/bin/sh
# Start tools/test-nats.sh up first. Tests using raw also need Postgres.
set -eu
case "${1:-}" in
  demo|raw|knowledge|knowledge-builder|collector-imap|collector-caldav|ai-router|llm-deepseek|assistant|channel-telegram) module=$1 ;;
  *) echo "usage: $0 demo|raw|knowledge|knowledge-builder|collector-imap|collector-caldav|ai-router|llm-deepseek|assistant|channel-telegram" >&2; exit 2 ;;
esac
shift
cd "$(dirname "$0")/.."
if [ -z "${UV_PROJECT_ENVIRONMENT:-}" ] && grep -qi microsoft /proc/version 2>/dev/null; then
  export UV_PROJECT_ENVIRONMENT="$HOME/.venvs/alterme-sdk"
fi

(
  cd "modules/$module"
  uv run --project ../../sdk/python --locked ruff check --config ../../sdk/python/pyproject.toml .
  uv run --project ../../sdk/python --locked ruff format --check --config ../../sdk/python/pyproject.toml .
)

export ALTERME_REQUIRE_NATS=1
if [ "$module" = assistant ]; then
  uv run --project sdk/python --locked ruff check --config sdk/python/pyproject.toml tools/acceptance/chat_data.py
  uv run --project sdk/python --locked ruff format --check --config sdk/python/pyproject.toml tools/acceptance/chat_data.py
fi
case "$module" in
  ai-router|llm-deepseek|channel-telegram)
    if [ "$module" = ai-router ]; then
      uv run --project sdk/python --locked ruff check --config sdk/python/pyproject.toml tools/acceptance/llm-fake/
      uv run --project sdk/python --locked ruff format --check --config sdk/python/pyproject.toml tools/acceptance/llm-fake/
    fi
    exec uv run --project sdk/python --locked --with 'aiohttp>=3.12,<4' python -m pytest -q "modules/$module"/tests "$@"
    ;;
esac

image=$(awk '
  /PostgresImage = Image\{/ { inside = 1 }
  inside && /Name:/   { gsub(/[",]/, "", $2); n = $2 }
  inside && /Digest:/ { gsub(/[",]/, "", $2); print n "@" $2; exit }
' core/internal/system/images.go)
case "$image" in
  *@sha256:*) ;;
  *) echo "no Postgres image pin" >&2; exit 1 ;;
esac

password=$(python3 -c 'import secrets; print(secrets.token_hex(24))')
pg=$(docker run --rm -d -p 127.0.0.1::5432 -e POSTGRES_PASSWORD="$password" "$image")
mail=
tls=
cleanup() {
  docker rm -f "$pg" >/dev/null 2>&1 || true
  if [ -n "$mail" ]; then docker rm -f "$mail" >/dev/null 2>&1 || true; fi
  if [ -n "$tls" ]; then rm -rf "$tls"; fi
}
trap cleanup EXIT
port=$(docker port "$pg" 5432/tcp)
dsn="postgresql://postgres:$password@$port/postgres"
case "$module" in
  demo) export ALTERME_DEMO_TEST_DSN="$dsn" ;;
  raw|collector-imap|collector-caldav|assistant) export ALTERME_RAW_TEST_DSN="$dsn" ;;
  knowledge) export ALTERME_KNOWLEDGE_TEST_DSN="$dsn" ;;
  knowledge-builder) export ALTERME_BUILDER_TEST_DSN="$dsn" ;;
esac
if [ "$module" = collector-imap ]; then
  # A private one-day certificate exercises the normal verified IMAPS connection.
  tls=$(mktemp -d)
  secret=$(openssl rand -hex 18)
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=localhost' \
    -addext 'subjectAltName=IP:127.0.0.1,DNS:localhost' \
    -keyout "$tls/key.pem" -out "$tls/ca.pem" 2>/dev/null
  openssl pkcs12 -export -in "$tls/ca.pem" -inkey "$tls/key.pem" \
    -out "$tls/mail.p12" -passout "pass:$secret"
  chmod 644 "$tls/mail.p12"
  opts="-Dgreenmail.setup.test.imaps -Dgreenmail.hostname=0.0.0.0"
  opts="$opts -Dgreenmail.users=alice:$secret@example.com,bob:$secret@example.com"
  opts="$opts -Dgreenmail.tls.keystore.file=/tmp/mail.p12 -Dgreenmail.tls.keystore.password=$secret"
  mail=$(docker create -p 127.0.0.1::3993 -e "GREENMAIL_OPTS=$opts" \
    greenmail/standalone:2.1.16@sha256:6922187fce3d4947e558f13e19f0902344506361f45aa765f952d42c0b508a3a)
  docker cp "$tls/mail.p12" "$mail:/tmp/mail.p12"
  docker start "$mail" >/dev/null
  mail_port=$(docker port "$mail" 3993/tcp)
  export ALTERME_TEST_IMAP_PORT="${mail_port##*:}" ALTERME_TEST_IMAP_PASSWORD="$secret"
  export ALTERME_TEST_IMAP_CA="$tls/ca.pem"
fi
if [ "$module" = collector-caldav ]; then
  # Radicale with a one-off password; plain HTTP stays on the loopback address.
  dav_dir=$(mktemp -d)
  dav_secret=$(openssl rand -hex 18)
  printf 'alice:%s\n' "$dav_secret" > "$dav_dir/users"
  printf '[server]\nhosts = 0.0.0.0:5232\n[auth]\ntype = htpasswd\nhtpasswd_filename = /config/users\nhtpasswd_encryption = plain\n[storage]\nfilesystem_folder = /data/collections\n' > "$dav_dir/config"
  chmod 644 "$dav_dir/users" "$dav_dir/config"
  mail=$(docker create -p 127.0.0.1::5232 \
    tomsquest/docker-radicale:3.5.4.0@sha256:99a1145aafab55f211389a303a553109d06ff2c00f634847a52b8561bd01f172)
  docker cp "$dav_dir/config" "$mail:/config/config"
  docker cp "$dav_dir/users" "$mail:/config/users"
  rm -rf "$dav_dir"
  docker start "$mail" >/dev/null
  export ALTERME_TEST_CALDAV_URL="http://$(docker port "$mail" 5232/tcp)/" ALTERME_TEST_CALDAV_PASSWORD="$dav_secret"
fi
n=0
until docker exec "$pg" pg_isready -h 127.0.0.1 -U postgres >/dev/null 2>&1; do
  n=$((n + 1))
  if [ "$n" -gt 60 ]; then docker logs "$pg"; exit 1; fi
  sleep 1
done

uv run --project sdk/python --locked --with 'psycopg[binary]>=3.2' --with 'aiohttp>=3.12,<4' \
  --with 'icalendar>=6,<7' python -m pytest -q "modules/$module"/tests "$@"
