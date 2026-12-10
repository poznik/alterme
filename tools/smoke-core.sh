#!/bin/sh
# Smoke test of the core image: HTTPS, the one-time code, registration once.
# Usage: tools/smoke-core.sh <image-tag>   (builds core/ into that tag first)
set -eu

tag=${1:?image tag}
name=alterme-core-smoke
volume=alterme-core-smoke
port=${SMOKE_PORT:-8443}
base=https://localhost:$port

cleanup() {
  docker rm -f "$name" >/dev/null 2>&1 || true
  docker volume rm "$volume" >/dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup

docker buildx build --load --platform linux/amd64 -t "$tag" core
docker run -d --name "$name" -p "$port:8443" -v "$volume:/data" "$tag" >/dev/null

for _ in $(seq 1 30); do
  curl -ksf "$base/api/health" >/dev/null && break
  sleep 1
done
curl -ksf "$base/api/health" | grep -q '"status":"ok"'
curl -ksf "$base/" | grep -q '<div id="root">'
curl -ksf "$base/health" | grep -q '<div id="root">'
curl -ksf "$base/api/session" | grep -q '"state":"setup"'
docker logs "$name" | grep -q '"msg":"setup code"'

post_setup() {
  curl -ks -o /dev/null -w '%{http_code}' -X POST "$base/api/setup" \
    -H 'Content-Type: application/json' \
    -d "{\"code\":\"$1\",\"login\":\"alice\",\"password\":\"correct horse battery staple\",\"snapshot_password\":\"another long passphrase here\"}"
}

status=$(post_setup AAAA-AAAA-AAAA-AAAA)
[ "$status" = 403 ] || { echo "wrong code: HTTP $status"; exit 1; }

code=$(docker exec "$name" /alterme-core setup-code)
status=$(post_setup "$code")
[ "$status" = 201 ] || { echo "setup: HTTP $status"; docker logs "$name"; exit 1; }

status=$(post_setup "$code")
[ "$status" = 409 ] || { echo "second setup: HTTP $status"; exit 1; }
if docker exec "$name" /alterme-core setup-code >/dev/null 2>&1; then
  echo "setup-code issued a code after registration"; exit 1
fi

# Data survives a restart; the certificate is reused.
fp=$(docker logs "$name" | grep '"msg":"tls certificate"' | head -1 | sed 's/.*"sha256":"\([^"]*\)".*/\1/')
docker restart "$name" >/dev/null
for _ in $(seq 1 30); do
  curl -ksf "$base/api/health" >/dev/null && break
  sleep 1
done
curl -ksf "$base/api/session" | grep -q '"state":"login"'
docker logs "$name" | grep '"msg":"tls certificate"' | tail -1 | grep -q "$fp"

echo "smoke test passed"
