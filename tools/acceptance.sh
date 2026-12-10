#!/bin/sh
# Acceptance test of module instances: local registry by digest, catalog index,
# consent, sandboxed probe & probe-net, isolation (bus, files, DB, volume,
# read-only rootfs, internet toggle), hot config reload, stop/start, removal.
# Usage: tools/acceptance.sh <core-image-tag> [--no-build]
set -eu

tag=${1:?image tag}
build=${2:-}
i=alterme-accept
port=${ACCEPT_PORT:-8444}
reg_port=${ACCEPT_REGISTRY_PORT:-5050}
reg_name=alterme-accept-reg
base=https://localhost:$port
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/.." && pwd)
tmpdir=$(mktemp -d)
jar=$tmpdir/cookies
tcp_port_file=$tmpdir/tcp_port
tcp_pid=""

cleanup() {
  if [ -n "$tcp_pid" ]; then
    kill "$tcp_pid" >/dev/null 2>&1 || true
  fi
  docker rm -f "$reg_name" >/dev/null 2>&1 || true
  "$here/dev-down.sh" "$i" --volumes >/dev/null 2>&1 || true
  rm -rf "$tmpdir"
}
trap cleanup EXIT
docker rm -f "$reg_name" >/dev/null 2>&1 || true
"$here/dev-down.sh" "$i" --volumes >/dev/null 2>&1 || true

fail() {
  echo "FAIL: $*"
  echo "--- core log"; docker logs "$i-core" 2>&1 | tail -40 || true
  echo "--- probe-a log"; docker logs "$i-mod-probe-a" 2>&1 | tail -30 || true
  echo "--- probe-b log"; docker logs "$i-mod-probe-b" 2>&1 | tail -30 || true
  exit 1
}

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
"") docker buildx build --load --platform linux/amd64 -t "$tag" "$root/core" ;;
*) echo "usage: $0 <image-tag> [--no-build]" >&2; exit 2 ;;
esac

# 1. Start local registry and temporary host TCP listener on Docker bridge gateway.
docker run -d --name "$reg_name" -p "127.0.0.1:$reg_port:5000" registry:2 >/dev/null
wait_for 30 curl -sf "http://127.0.0.1:$reg_port/v2/" || fail "local registry did not start"

gw=$(docker network inspect bridge --format '{{(index .IPAM.Config 0).Gateway}}')
[ -n "$gw" ] || fail "cannot determine Docker bridge gateway"
python3 -c '
import socket, sys, time
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("0.0.0.0", 0))
s.listen(16)
with open(sys.argv[1], "w") as f:
    f.write(str(s.getsockname()[1]))
while True:
    c, _ = s.accept()
    c.close()
' "$tcp_port_file" &
tcp_pid=$!
wait_for 10 test -s "$tcp_port_file" || fail "TCP listener failed"
tcp_port=$(cat "$tcp_port_file")

# 2. Build & push probe and probe-net images to the local registry, build index.json.
reg_host="127.0.0.1:$reg_port"
ctx_dir="$tmpdir/ctx"
mkdir -p "$ctx_dir/sdk/python" "$ctx_dir/tools/acceptance/probe"
cp -R "$root/contracts" "$ctx_dir/contracts"
cp -R "$root/sdk/python/src" "$root/sdk/python/pyproject.toml" "$root/sdk/python/README.md" "$ctx_dir/sdk/python/"
cp -R "$here/acceptance/probe/." "$ctx_dir/tools/acceptance/probe/"

docker build -f "$ctx_dir/tools/acceptance/probe/Dockerfile" \
  --build-arg MANIFEST=manifest-probe.yaml \
  --build-arg REGISTRY="$reg_host" \
  -t "$reg_host/alterme-probe:1.0.0" "$ctx_dir" >/dev/null
docker push "$reg_host/alterme-probe:1.0.0" >/dev/null
probe_ref=$(docker inspect --format '{{index .RepoDigests 0}}' "$reg_host/alterme-probe:1.0.0")

docker build -f "$ctx_dir/tools/acceptance/probe/Dockerfile" \
  --build-arg MANIFEST=manifest-probe-net.yaml \
  --build-arg REGISTRY="$reg_host" \
  -t "$reg_host/alterme-probe-net:1.0.0" "$ctx_dir" >/dev/null
docker push "$reg_host/alterme-probe-net:1.0.0" >/dev/null
probe_net_ref=$(docker inspect --format '{{index .RepoDigests 0}}' "$reg_host/alterme-probe-net:1.0.0")

sed "s|127.0.0.1:5000|$reg_host|g" "$here/acceptance/probe/manifest-probe.yaml" > "$tmpdir/manifest-probe.yaml"
sed "s|127.0.0.1:5000|$reg_host|g" "$here/acceptance/probe/manifest-probe-net.yaml" > "$tmpdir/manifest-probe-net.yaml"

uv --project "$root/sdk/python" run python "$here/catalog.py" \
  --out "$tmpdir/index.json" \
  --entry "$tmpdir/manifest-probe.yaml=$probe_ref" \
  --entry "$tmpdir/manifest-probe-net.yaml=$probe_net_ref"

# 3. Seed catalog index into core volume and start installation.
docker volume create --label "alterme.install=$i" "$i-core" >/dev/null
docker run --rm -i -v "$i-core:/data" python:3.12-slim sh -c \
  'cat >/data/catalog-index.json && chown 65532:65532 /data /data/catalog-index.json && chmod 0644 /data/catalog-index.json' \
  < "$tmpdir/index.json"

ALTERME_CORE_FLAGS="--catalog file:///data/catalog-index.json" "$here/dev-up.sh" "$tag" "$i" "$port"
wait_for 30 curl -ksf "$base/api/health" || fail "core did not answer"

code=$(docker exec "$i-core" /alterme-core setup-code)
status=$(curl -ks -c "$jar" -o /dev/null -w '%{http_code}' -X POST "$base/api/setup" \
  -H 'Content-Type: application/json' \
  -d "{\"code\":\"$code\",\"login\":\"alice\",\"password\":\"correct horse battery staple\",\"snapshot_password\":\"another long passphrase here\"}")
[ "$status" = 201 ] || fail "setup: HTTP $status"

api() { curl -ksf -b "$jar" "$base$1"; }
api_post() { curl -ks -b "$jar" -H 'Content-Type: application/json' -X "$1" -d "$2" "$base$3"; }

# Wait for NATS and Postgres before installing instances.
component_ready() {
  api /api/components | tr '{' '\n' | grep "\"name\":\"$1\"" | grep '"state":"running"' | grep -q '"health":"healthy"'
}
wait_for 180 component_ready nats || fail "NATS not healthy"
wait_for 180 component_ready postgres || fail "Postgres not healthy"

# Ensure catalog is loaded.
wait_for 30 sh -c "curl -ksf -b '$jar' '$base/api/catalog' | grep -q '\"id\":\"probe\"'" || fail "catalog did not load"

rights_a=$(api /api/catalog/probe/1.0.0 | python3 -c 'import json,sys; print(json.load(sys.stdin)["rights_sha256"])')
rights_b=$(api /api/catalog/probe-net/1.0.0 | python3 -c 'import json,sys; print(json.load(sys.stdin)["rights_sha256"])')

# 4. Install probe-a and probe-b.
req_a=$(python3 -c 'import json,sys; print(json.dumps({"module":"probe","version":"1.0.0","name":"probe-a","config":{"greeting":"hi-a","peer":"probe-b","host_addr":sys.argv[1],"host_port":int(sys.argv[2]),"expect_internet":False},"secrets":{"token":"accept-token"},"rights_sha256":sys.argv[3]}))' "$gw" "$tcp_port" "$rights_a")
req_b=$(python3 -c 'import json,sys; print(json.dumps({"module":"probe-net","version":"1.0.0","name":"probe-b","config":{"greeting":"hi-b","peer":"probe-a","host_addr":sys.argv[1],"host_port":int(sys.argv[2]),"expect_internet":True},"secrets":{"token":"accept-token"},"rights_sha256":sys.argv[3]}))' "$gw" "$tcp_port" "$rights_b")

code_a=$(curl -ks -b "$jar" -o "$tmpdir/inst_a" -w '%{http_code}' -H 'Content-Type: application/json' -X POST -d "$req_a" "$base/api/instances")
[ "$code_a" = 202 ] || fail "install probe-a: HTTP $code_a $(cat "$tmpdir/inst_a")"
code_b=$(curl -ks -b "$jar" -o "$tmpdir/inst_b" -w '%{http_code}' -H 'Content-Type: application/json' -X POST -d "$req_b" "$base/api/instances")
[ "$code_b" = 202 ] || fail "install probe-b: HTTP $code_b $(cat "$tmpdir/inst_b")"

instance_ok() {
  api "/api/instances/$1" | python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d.get("phase")=="ready" and d.get("status")=="ok" else 1)'
}
wait_for 150 instance_ok probe-a || fail "probe-a not ok: $(api /api/instances/probe-a || true)"
wait_for 150 instance_ok probe-b || fail "probe-b not ok: $(api /api/instances/probe-b || true)"

# 5. Hot config reload (no container restart).
started_before=$(docker inspect -f '{{.State.StartedAt}}' "$i-mod-probe-a")
cfg_resp=$(api_post PUT '{"config":{"greeting":"hot-reloaded","peer":"probe-b","host_addr":"'"$gw"'","host_port":'"$tcp_port"',"expect_internet":false}}' /api/instances/probe-a/config)
echo "$cfg_resp" | grep -q '"restarted":false' || fail "expected hot config reload without restart: $cfg_resp"
started_after=$(docker inspect -f '{{.State.StartedAt}}' "$i-mod-probe-a")
[ "$started_before" = "$started_after" ] || fail "container restarted on hot config"

# 6. Stop, start, logs, delete.
curl -ksf -b "$jar" -X POST "$base/api/instances/probe-a/stop" >/dev/null
wait_for 30 sh -c "curl -ksf -b '$jar' '$base/api/instances/probe-a' | grep -q '\"state\":\"stopped\"'" || fail "probe-a did not stop"
curl -ksf -b "$jar" -X POST "$base/api/instances/probe-a/start" >/dev/null
wait_for 30 sh -c "curl -ksf -b '$jar' '$base/api/instances/probe-a' | grep -q '\"state\":\"running\"'" || fail "probe-a did not start"
api "/api/instances/probe-a/logs?tail=50" | grep -q '"logs"' || fail "logs missing"

for n in probe-a probe-b; do
  del_code=$(curl -ks -b "$jar" -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' -X DELETE -d "{\"confirm\":\"$n\"}" "$base/api/instances/$n")
  [ "$del_code" = 204 ] || fail "delete $n: HTTP $del_code"
done

! docker ps -a --format '{{.Names}}' | grep -q "^$i-mod-" || fail "module containers left after delete"
! docker volume ls -q --filter "label=alterme.install=$i" | grep -q "^$i-mod-" || fail "module volumes left after delete"
mod_dbs=$(docker exec "$i-postgres" psql -U postgres -tAc "SELECT datname FROM pg_database WHERE datname LIKE 'mod_%'")
[ -z "$mod_dbs" ] || fail "module databases left after delete: $mod_dbs"
api /api/instances | grep -q '"instances":\[\]' || fail "instances list not empty after delete"

echo "acceptance test passed"
