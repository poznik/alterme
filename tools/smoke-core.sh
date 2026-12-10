#!/bin/sh
# Smoke test of an installation: the proxy and the core from the image, HTTPS,
# the one-time code, registration once, NATS and Postgres brought up by the
# core, and NATS started again after docker kill with the incident logged.
# Usage: tools/smoke-core.sh <image-tag> [--no-build]
# Builds core/ for amd64 into that tag first; --no-build uses the tag as it is.
set -eu

tag=${1:?image tag}
build=${2:-}
i=alterme-smoke
port=${SMOKE_PORT:-8443}
ui_port=${SMOKE_UI_PORT:-$((port + 1))}
base=https://localhost:$port
here=$(dirname "$0")
jar=$(mktemp)

cleanup() {
  rm -f "$jar"
  "$here/dev-down.sh" "$i" --volumes >/dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup
jar=$(mktemp)

fail() {
  echo "FAIL: $*"
  echo "--- core log"; docker logs "$i-core" 2>&1 | tail -40
  echo "--- proxy log"; docker logs "$i-proxy" 2>&1 | tail -20
  exit 1
}

# wait_for <seconds> <command...>: retry the command once a second.
wait_for() {
  n=$1; shift
  while [ "$n" -gt 0 ]; do
    if "$@" >/dev/null 2>&1; then return 0; fi
    n=$((n - 1)); sleep 1
  done
  return 1
}

case "$build" in
--no-build) docker image inspect "$tag" >/dev/null || fail "no image $tag" ;;
"") docker buildx build --load --platform linux/amd64 -t "$tag" core ;;
*) echo "usage: $0 <image-tag> [--no-build]" >&2; exit 2 ;;
esac
"$here/dev-up.sh" "$tag" "$i" "$port" "$ui_port"

wait_for 30 curl -ksf "$base/api/health" || fail "core did not answer"
curl -ksf "$base/api/health" | grep -q '"status":"ok"'
curl -ksf "$base/" | grep -q '<div id="root">'
curl -ksf "$base/health" | grep -q '<div id="root">'
curl -ksf "$base/api/session" | grep -q '"state":"setup"'
docker logs "$i-core" | grep -q '"msg":"setup code"'

post_setup() {
  curl -ks -c "$jar" -o /dev/null -w '%{http_code}' -X POST "$base/api/setup" \
    -H 'Content-Type: application/json' \
    -d "{\"code\":\"$1\",\"login\":\"alice\",\"password\":\"correct horse battery staple\",\"snapshot_password\":\"another long passphrase here\"}"
}

status=$(post_setup AAAA-AAAA-AAAA-AAAA)
[ "$status" = 403 ] || fail "wrong code: HTTP $status"

code=$(docker exec "$i-core" /alterme-core setup-code)
status=$(post_setup "$code")
[ "$status" = 201 ] || fail "setup: HTTP $status"

status=$(curl -ks -o /dev/null -w '%{http_code}' -X POST "$base/api/setup" -H 'Content-Type: application/json' \
  -d "{\"code\":\"$code\",\"login\":\"bob\",\"password\":\"correct horse battery staple\",\"snapshot_password\":\"another long passphrase here\"}")
[ "$status" = 409 ] || fail "second setup: HTTP $status"
if docker exec "$i-core" /alterme-core setup-code >/dev/null 2>&1; then
  fail "setup-code issued a code after registration"
fi

api() { curl -ksf -b "$jar" "$base$1"; }

# component <name> <state> <health>: the component is in that state.
component() {
  api /api/components | tr '{' '\n' | grep "\"name\":\"$1\"" | grep "\"state\":\"$2\"" | grep -q "\"health\":\"$3\""
}

# The core pulls the images, creates the network, the volumes and the
# containers; the first pull of Postgres takes a while.
wait_for 240 component nats running healthy || fail "NATS not healthy: $(api /api/components)"
wait_for 120 component postgres running healthy || fail "Postgres not healthy: $(api /api/components)"
wait_for 120 component gate running healthy || fail "Gate not healthy: $(api /api/components)"
component docker running healthy || fail "Docker connection: $(api /api/components)"
api /api/components/events | grep -q '"component":"nats","kind":"created"' || fail "no created event"

# The proxy refuses what the core must never do.
docker inspect -f '{{.HostConfig.Privileged}} {{.HostConfig.ReadonlyRootfs}} {{.Config.User}}' "$i-nats" |
  grep -q '^false true 65532:65532$' || fail "NATS sandbox: $(docker inspect -f '{{json .HostConfig}}' "$i-nats")"
docker inspect -f '{{.HostConfig.Privileged}} {{.HostConfig.ReadonlyRootfs}} {{.Config.User}}' "$i-gate" |
  grep -q '^false true 65532:65532$' || fail "Gate sandbox: $(docker inspect -f '{{json .HostConfig}}' "$i-gate")"
[ "$(docker inspect -f '{{.HostConfig.NetworkMode}}' "$i-gate")" = "$i" ] || fail "Gate network is not internal $i"
[ "$(docker inspect -f '{{.HostConfig.NetworkMode}}' "$i-proxy")" = none ] || fail "the proxy has a network"
[ "$(docker network inspect -f '{{.Internal}}' "$i")" = true ] || fail "the installation network is not internal"

# Done criterion of step 3: kill NATS, the core starts it again and logs it.
docker kill "$i-nats" >/dev/null
wait_for 30 sh -c "curl -ksf -b '$jar' '$base/api/components/events' | grep -q '\"component\":\"nats\",\"kind\":\"exited\"'" ||
  fail "no exited event: $(api /api/components/events)"
wait_for 60 component nats running healthy || fail "NATS not back: $(api /api/components)"
api /api/components/events | grep -q '"component":"nats","kind":"restarted"' ||
  fail "no restarted event: $(api /api/components/events)"
[ "$(docker inspect -f '{{.State.Running}}' "$i-nats")" = true ] || fail "NATS container not running"

# Data survives a restart of the core; the certificate is reused.
fp=$(docker logs "$i-core" | grep '"msg":"tls certificate"' | head -1 | sed 's/.*"sha256":"\([^"]*\)".*/\1/')
docker restart "$i-core" >/dev/null
wait_for 30 curl -ksf "$base/api/health" || fail "core did not come back"
curl -ksf "$base/api/session" | grep -q '"state":"login"' || fail "owner lost after restart"
docker logs "$i-core" | grep '"msg":"tls certificate"' | tail -1 | grep -q "$fp" || fail "certificate changed"
wait_for 60 component nats running healthy || fail "NATS not healthy after core restart: $(api /api/components)"

echo "smoke test passed"
