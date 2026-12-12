#!/bin/sh
# Run a data owner in a disposable database. Start tools/test-nats.sh up first.
set -eu
case "${1:-}" in demo|raw) module=$1 ;; *) echo "usage: $0 demo|raw" >&2; exit 2 ;; esac
cd "$(dirname "$0")/.."
if [ -z "${UV_PROJECT_ENVIRONMENT:-}" ] && grep -qi microsoft /proc/version 2>/dev/null; then
  export UV_PROJECT_ENVIRONMENT="$HOME/.venvs/alterme-sdk"
fi

(
  cd "modules/$module"
  uv run --project ../../sdk/python --locked ruff check --config ../../sdk/python/pyproject.toml .
  uv run --project ../../sdk/python --locked ruff format --check --config ../../sdk/python/pyproject.toml .
)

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
trap 'docker rm -f "$pg" >/dev/null 2>&1 || true' EXIT
port=$(docker port "$pg" 5432/tcp)
dsn="postgresql://postgres:$password@$port/postgres"
case "$module" in
  demo) export ALTERME_DEMO_TEST_DSN="$dsn" ;;
  raw) export ALTERME_RAW_TEST_DSN="$dsn" ;;
esac
export ALTERME_REQUIRE_NATS=1
n=0
until docker exec "$pg" pg_isready -h 127.0.0.1 -U postgres >/dev/null 2>&1; do
  n=$((n + 1))
  if [ "$n" -gt 60 ]; then docker logs "$pg"; exit 1; fi
  sleep 1
done

uv run --project sdk/python --locked --with 'psycopg[binary]>=3.2' --with 'aiohttp>=3.12,<4' \
  python -m pytest -q "modules/$module"/tests
