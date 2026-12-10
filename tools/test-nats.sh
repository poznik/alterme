#!/bin/sh
# Start or stop the NATS server the SDK tests run against: the same pinned image
# as the core uses, with JetStream and one nkey user generated on each start.
# Usage: tools/test-nats.sh up|down
# After "up", pytest in sdk/python finds the server through sdk/python/.test-nats/.
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
name=${ALTERME_TEST_NATS_NAME:-alterme-test-nats}
port=${ALTERME_TEST_NATS_PORT:-14222}
dir="$root/sdk/python/.test-nats"

case "${1:-}" in
up) ;;
down)
  docker rm -f "$name" >/dev/null 2>&1 || true
  rm -rf "$dir"
  exit 0
  ;;
*)
  echo "usage: $0 up|down" >&2
  exit 2
  ;;
esac

# The image pin lives in the core: take the NATS block from images.go.
images="$root/core/internal/system/images.go"
image=$(awk '
  /NATSImage = Image\{/ { inside = 1 }
  inside && /Name:/   { gsub(/[",]/, "", $2); n = $2 }
  inside && /Digest:/ { gsub(/[",]/, "", $2); d = $2 }
  inside && /^\t\}/   { print n "@" d; exit }
' "$images")
case "$image" in
*@sha256:*) ;;
*)
  echo "no NATS image pin in $images" >&2
  exit 1
  ;;
esac

# In WSL the Linux venv must not replace the Windows one in sdk/python/.venv.
if [ -z "${UV_PROJECT_ENVIRONMENT:-}" ] && grep -qi microsoft /proc/version 2>/dev/null; then
  export UV_PROJECT_ENVIRONMENT="$HOME/.venvs/alterme-sdk"
fi

rm -rf "$dir"
mkdir -p "$dir"
uv run --project "$root/sdk/python" --quiet python -m alterme.testing.nats_conf "$dir"

docker rm -f "$name" >/dev/null 2>&1 || true
docker run -d --name "$name" -p "127.0.0.1:$port:4222" \
  -v "$dir:/etc/alterme-test:ro" --tmpfs /data \
  "$image" -c /etc/alterme-test/nats.conf >/dev/null

i=0
until docker logs "$name" 2>&1 | grep -q "Server is ready"; do
  i=$((i + 1))
  if [ "$i" -gt 50 ]; then
    docker logs "$name" >&2
    echo "NATS did not start" >&2
    exit 1
  fi
  sleep 0.2
done

echo "nats://127.0.0.1:$port" >"$dir/url"
echo "ALTERME_TEST_NATS=nats://127.0.0.1:$port"
echo "ALTERME_TEST_NATS_SEED=$dir/user.seed"
