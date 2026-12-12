#!/bin/sh
# Acceptance test of module instances: local registry by digest, catalog index,
# consent, sandboxed probe & probe-net, isolation (bus, files, DB, volume,
# read-only rootfs, internet toggle), demo notebook, hot config reload,
# stop/start, removal.
# Usage: tools/acceptance.sh <core-image-tag> [--no-build] [--stage1]
set -eu

tag=${1:?image tag}
build=${2:-}
scenario=${3:---with-probes}
case "$scenario" in --with-probes|--stage1) ;; *) exit 2 ;; esac
run_id=$(python3 -c 'import secrets; print(secrets.token_hex(6))')
i=alterme-accept-$run_id
r_install=alterme-restore-$run_id
port=${ACCEPT_PORT:-8444}
ui_port=${ACCEPT_UI_PORT:-$((port + 1))}
reg_port=${ACCEPT_REGISTRY_PORT:-5050}
reg_name=$i-reg
base=https://localhost:$port
ui_base=https://localhost:$ui_port
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/.." && pwd)
tmpdir=$(mktemp -d)
jar=$tmpdir/cookies
tcp_port_file=$tmpdir/tcp_port
tcp_pid=""
demo_instances="demo-v10 demo-v11 demo-v20"
reg_host="127.0.0.1:$reg_port/$run_id"

# Only touch references under this run's private registry prefix. Docker can
# keep a digest reference after its last tag is removed.
remove_module_images() {
  [ -s "$tmpdir/images" ] || return 0
  while read -r image_tag image_ref; do
    for ref in "$image_tag" "$image_ref"; do
      if docker image inspect "$ref" >/dev/null 2>&1; then
        docker image rm --no-prune "$ref" >/dev/null || return 1
      fi
    done
  done < "$tmpdir/images"
}

cleanup() {
  if [ -n "${meter_pid:-}" ]; then
    touch "$tmpdir/stop"
    wait "$meter_pid" || true
  fi
  if [ -n "${test_mail:-}" ]; then
    docker rm -f "$test_mail" >/dev/null 2>&1 || true
  fi
  if [ -n "$tcp_pid" ]; then
    kill "$tcp_pid" >/dev/null 2>&1 || true
  fi
  docker rm -f "$reg_name" >/dev/null 2>&1 || true
  "$here/dev-down.sh" "$i" --volumes >/dev/null 2>&1 || true
  "$here/dev-down.sh" "$r_install" --volumes >/dev/null 2>&1 || true
  remove_module_images >/dev/null 2>&1 || true
  rm -rf "$tmpdir"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*"
  echo "--- core log"; docker logs "$i-core" 2>&1 | tail -40 || true
  echo "--- gate log"; docker logs "$i-gate" 2>&1 | tail -30 || true
  echo "--- probe-a log"; docker logs "$i-mod-probe-a" 2>&1 | tail -30 || true
  echo "--- probe-b log"; docker logs "$i-mod-probe-b" 2>&1 | tail -30 || true
  if docker container inspect "$r_install-core" >/dev/null 2>&1; then
    for part in core mod-probe-a mod-probe-b mod-demo-up; do
      echo "--- restored $part log"; docker logs "$r_install-$part" 2>&1 | tail -40 || true
    done
  fi
  for demo_log in $demo_instances; do
    echo "--- $demo_log log"; docker logs "$i-mod-$demo_log" 2>&1 | tail -30 || true
  done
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
if [ "$scenario" = --stage1 ]; then
  . "$here/acceptance/stage1/fixtures.sh"
else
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
fi

# 2. Build & push the demo and probe images, then write the local catalog.
sh "$here/acceptance/build-catalog.sh" "$reg_host" "$tmpdir/index.json" "$scenario"
python3 - "$reg_host" "$tmpdir/index.json" > "$tmpdir/images" <<'PY'
import json, re, sys
with open(sys.argv[2]) as index:
    modules = json.load(index)["modules"]
for module in modules:
    ref = module["image"]
    if not re.fullmatch(re.escape(sys.argv[1]) + r"/[a-z0-9-]+@sha256:[0-9a-f]{64}", ref):
        sys.exit("unexpected test image reference")
    print(ref.split("@")[0] + ":" + module["version"], ref)
PY

# 3. Seed catalog index into core volume and start installation.
docker volume create --label "alterme.install=$i" "$i-core" >/dev/null
docker run --rm -i -v "$i-core:/data" python:3.12-slim sh -c \
  'cat >/data/catalog-index.json && chown 65532:65532 /data /data/catalog-index.json && chmod 0644 /data/catalog-index.json' \
  < "$tmpdir/index.json"

ALTERME_CORE_FLAGS="--catalog file:///data/catalog-index.json" "$here/dev-up.sh" "$tag" "$i" "$port" "$ui_port"
wait_for 30 curl -ksf "$base/api/health" || fail "core did not answer"

code=$(docker exec "$i-core" /alterme-core setup-code)
status=$(curl -ks -c "$jar" -o /dev/null -w '%{http_code}' -X POST "$base/api/setup" \
  -H 'Content-Type: application/json' \
  -d "{\"code\":\"$code\",\"login\":\"alice\",\"password\":\"correct horse battery staple\",\"snapshot_password\":\"another long passphrase here\"}")
[ "$status" = 201 ] || fail "setup: HTTP $status"

if [ "$scenario" = --stage1 ]; then
  . "$here/acceptance/stage1/check.sh"
  exit 0
fi

api() { curl -ksf -b "$jar" "$base$1"; }
api_post() { curl -ks -b "$jar" -H 'Content-Type: application/json' -X "$1" -d "$2" "$base$3"; }

# Wait for NATS, Postgres and Gate before installing instances.
component_ready() {
  api /api/components | tr '{' '\n' | grep "\"name\":\"$1\"" | grep '"state":"running"' | grep -q '"health":"healthy"'
}
wait_for 180 component_ready nats || fail "NATS not healthy"
wait_for 180 component_ready postgres || fail "Postgres not healthy"
wait_for 120 component_ready gate || fail "Gate not healthy: $(api /api/components || true)"

# Check the UI proxy (:ui_port) with and without session.
[ "$(curl -ks -o /dev/null -w '%{http_code}' "$ui_base/ui/gate/api/status")" = 401 ] || fail "gate API without cookie must return 401"
[ "$(curl -ks -o /dev/null -w '%{http_code}' "$ui_base/ui/gate/")" = 302 ] || fail "gate UI without cookie must redirect to login"
[ "$(curl -ks -b "$jar" -o /dev/null -w '%{http_code}' "$ui_base/ui/gate/")" = 200 ] || fail "gate UI with session failed"
gate_api() { curl -ksf -b "$jar" "$ui_base/ui/gate$1"; }
gate_post() {
  m=$1; body=$2; path=$3; shift 3
  curl -ks -b "$jar" -H 'Content-Type: application/json' -X "$m" -d "$body" "$@" "$ui_base/ui/gate$path"
}

# Create sphere kids and members Alice & Bob before installing instances.
[ "$(gate_post POST '{"id":"kids","title":"Дети"}' /api/spheres -o /dev/null -w '%{http_code}')" = 201 ] || fail "create sphere kids"
[ "$(gate_post POST '{"id":"m_alice","name":"Алиса","read":["family"],"write":["family"],"acts":[]}' /api/members -o /dev/null -w '%{http_code}')" = 201 ] || fail "create m_alice"
[ "$(gate_post POST '{"id":"m_bob","name":"Боб","read":["family","work"],"write":["family"],"acts":[]}' /api/members -o /dev/null -w '%{http_code}')" = 201 ] || fail "create m_bob"

# Ensure catalog is loaded.
wait_for 30 sh -c "curl -ksf -b '$jar' '$base/api/catalog' | grep -q '\"id\":\"probe\"'" || fail "catalog did not load"

rights_a=$(api /api/catalog/probe/1.0.0 | python3 -c 'import json,sys; print(json.load(sys.stdin)["rights_sha256"])')
rights_b=$(api /api/catalog/probe-net/1.0.0 | python3 -c 'import json,sys; print(json.load(sys.stdin)["rights_sha256"])')

# 4. Install probe-a and probe-b (with service_spheres=["work"] for probe-b).
req_a=$(python3 -c 'import json,sys; print(json.dumps({"module":"probe","version":"1.0.0","name":"probe-a","config":{"greeting":"hi-a","peer":"probe-b","host_addr":sys.argv[1],"host_port":int(sys.argv[2]),"expect_internet":False},"secrets":{"token":"accept-token"},"rights_sha256":sys.argv[3]}))' "$gw" "$tcp_port" "$rights_a")
req_b=$(python3 -c 'import json,sys; print(json.dumps({"module":"probe-net","version":"1.0.0","name":"probe-b","config":{"greeting":"hi-b","peer":"probe-a","host_addr":sys.argv[1],"host_port":int(sys.argv[2]),"expect_internet":True,"leak":False},"secrets":{"token":"accept-token"},"rights_sha256":sys.argv[3],"service_spheres":["work"]}))' "$gw" "$tcp_port" "$rights_b")

code_a=$(curl -ks -b "$jar" -o "$tmpdir/inst_a" -w '%{http_code}' -H 'Content-Type: application/json' -X POST -d "$req_a" "$base/api/instances")
[ "$code_a" = 202 ] || fail "install probe-a: HTTP $code_a $(cat "$tmpdir/inst_a")"
code_b=$(curl -ks -b "$jar" -o "$tmpdir/inst_b" -w '%{http_code}' -H 'Content-Type: application/json' -X POST -d "$req_b" "$base/api/instances")
[ "$code_b" = 202 ] || fail "install probe-b: HTTP $code_b $(cat "$tmpdir/inst_b")"

instance_ok() {
  api "/api/instances/$1" | python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d.get("phase")=="ready" and d.get("state")=="running" and d.get("status")=="ok" else 1)'
}
wait_for 150 instance_ok probe-a || fail "probe-a not ok: $(api /api/instances/probe-a || true)"
wait_for 150 instance_ok probe-b || fail "probe-b not ok: $(api /api/instances/probe-b || true)"

# 5. Hot config reload (no container restart).
started_before=$(docker inspect -f '{{.State.StartedAt}}' "$i-mod-probe-a")
cfg_resp=$(api_post PUT '{"config":{"greeting":"hot-reloaded","peer":"probe-b","host_addr":"'"$gw"'","host_port":'"$tcp_port"',"expect_internet":false}}' /api/instances/probe-a/config)
echo "$cfg_resp" | grep -q '"restarted":false' || fail "expected hot config reload without restart: $cfg_resp"
started_after=$(docker inspect -f '{{.State.StartedAt}}' "$i-mod-probe-a")
[ "$started_before" = "$started_after" ] || fail "container restarted on hot config"

# 5a. Gatekeeper checks: direct HTTP without proxy signature, passes, core-down resilience, canary & urgent key rotation.
docker exec "$i-mod-probe-a" python3 -c "
import urllib.request, urllib.error
try:
    urllib.request.urlopen('http://$i-gate:8080/api/status', timeout=3)
    raise SystemExit('unsigned direct request succeeded')
except urllib.error.HTTPError as e:
    assert e.code == 403, f'expected 403, got {e.code}'
" || fail "direct unsigned gate HTTP must return 403"

place_code=$(gate_post POST '{"id":"pl_test","title":"Тест","channel":"probe-b","address":"room:1","assistant":"probe-a","write":["family"],"members":["m_alice","m_bob"]}' /api/places -o /dev/null -w '%{http_code}')
[ "$place_code" = 201 ] || fail "create pl_test: HTTP $place_code"

check_passes_in_probe() {
  docker exec -i "$i-mod-probe-a" python3 - <<'PY'
import asyncio, json, nats
from alterme import envelope, instance
from alterme.proof import sign_request

async def main():
    inst = instance.load()
    errs = []

    async def on_err(exc):
        errs.append(str(exc))

    nc = await nats.connect(
        inst.nats_url,
        nkeys_seed=str(inst.creds),
        inbox_prefix=f"_INBOX.{inst.name}",
        error_cb=on_err,
    )
    try:
        async def call(iface, method, body, target="", pass_tok=None, timeout=4):
            name, ver = iface.rsplit(".", 1)
            subj = f"rpc.{name}.{ver}.{method}" + (f".{target}" if target else "")
            hdrs = envelope.build(instance=inst.name, type=f"{name}.{method}.{ver}", pass_token=pass_tok)
            data = envelope.encode_body(body)
            if pass_tok:
                hdrs["ce-altersig"] = sign_request(inst.creds.read_bytes().strip(), subj, hdrs, data)
            rep = await nc.request(subj, data, headers=hdrs, timeout=timeout)
            return rep.headers.get("alter-status"), json.loads(rep.data)

        st, res = await call("gate.v1", "pass.issue", {"place": "pl_test", "member": "m_bob"})
        assert st == "ok" and res["read"] == ["family"], (st, res)
        tok = res["pass"]

        st, sec = await call("probe.v1", "secret", {}, target="probe-b", pass_tok=tok)
        assert st == "ok" and sec["sub"] == "m_bob" and sec["read"] == ["family"], (st, sec)

        st, _ = await call("gate.v1", "pass.issue", {"place": "pl_other", "member": "m_bob"})
        assert st == "denied", st

        try:
            await call("gate.v1", "pass.service", {}, timeout=1)
        except nats.errors.TimeoutError:
            pass
        else:
            raise AssertionError("pass module must not reach rpc.gate.v1.pass.service")
        assert any("permissions violation" in e.lower() and "pass.service" in e for e in errs), errs
        print(tok)
    finally:
        await nc.close()

asyncio.run(main())
PY
}

saved_pass=$(check_passes_in_probe) || fail "pass.issue / probe.v1.secret check failed"

docker exec -i "$i-mod-probe-b" python3 - <<'PY' || fail "probe-b service pass failed"
import asyncio, json, nats
from alterme import envelope, instance

async def main():
    inst = instance.load()
    nc = await nats.connect(inst.nats_url, nkeys_seed=str(inst.creds), inbox_prefix=f"_INBOX.{inst.name}")
    try:
        hdrs = envelope.build(instance=inst.name, type="gate.pass.service.v1")
        rep = await nc.request("rpc.gate.v1.pass.service", b"{}", headers=hdrs, timeout=4)
        assert rep.headers.get("alter-status") == "ok", rep.headers
        res = json.loads(rep.data)
        assert res["read"] == ["work"] and res["write"] == ["work"], res
    finally:
        await nc.close()

asyncio.run(main())
PY

# Core stop resilience: probe-a still gets passes from gate and probe-b verifies them while core is stopped.
docker stop "$i-core" >/dev/null
check_passes_in_probe >/dev/null || fail "gate failed while core was stopped"
docker start "$i-core" >/dev/null
wait_for 30 curl -ksf "$base/api/health" || fail "core did not come back after stop"
wait_for 60 component_ready gate || fail "gate component not ready after core restart"
# Gate and modules are reconciled independently. A module can answer a
# canary while the core still has no supervisor state for its hot reload.
wait_for 60 instance_ok probe-b || fail "probe-b not ready after core restart: $(api /api/instances/probe-b || true)"

# Live canary: ok -> leak -> ok.
canary_ok=$(gate_post POST '{}' /api/canary)
echo "$canary_ok" | grep -q '"status":"ok"' || fail "expected canary ok: $canary_ok"

leak_cfg=$(api_post PUT '{"config":{"greeting":"hi-b","peer":"probe-a","host_addr":"'"$gw"'","host_port":'"$tcp_port"',"expect_internet":true,"leak":true}}' /api/instances/probe-b/config)
echo "$leak_cfg" | grep -q '"restarted":false' || fail "expected hot reload for leak=true: $leak_cfg"
canary_leak=$(gate_post POST '{}' /api/canary)
echo "$canary_leak" | grep -q '"status":"leak"' || fail "expected canary leak: $canary_leak"
wait_for 20 sh -c "curl -ksf -b '$jar' '$base/api/components/events' | grep -q '\"kind\":\"canary_leak\"'" || fail "canary_leak event missing"

api_post PUT '{"config":{"greeting":"hi-b","peer":"probe-a","host_addr":"'"$gw"'","host_port":'"$tcp_port"',"expect_internet":true,"leak":false}}' /api/instances/probe-b/config >/dev/null
canary_back=$(gate_post POST '{}' /api/canary)
echo "$canary_back" | grep -q '"status":"ok"' || fail "expected canary back to ok: $canary_back"

# Urgent key rotation: previously issued pass must be rejected once probe's short JWKS cache expires.
rot_code=$(gate_post POST '{"urgent":true}' /api/keys/rotate -o /dev/null -w '%{http_code}')
[ "$rot_code" = 200 ] || fail "urgent rotate: HTTP $rot_code"

docker exec -i "$i-mod-probe-a" python3 - "$saved_pass" <<'PY' || fail "old pass was not rejected after urgent rotation"
import asyncio, json, sys, time, nats
from alterme import envelope, instance
from alterme.proof import sign_request

tok = sys.argv[1]

async def main():
    inst = instance.load()
    nc = await nats.connect(inst.nats_url, nkeys_seed=str(inst.creds), inbox_prefix=f"_INBOX.{inst.name}")
    try:
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            hdrs = envelope.build(instance=inst.name, type="probe.secret.v1", pass_token=tok)
            subject = "rpc.probe.v1.secret.probe-b"
            hdrs["ce-altersig"] = sign_request(inst.creds.read_bytes().strip(), subject, hdrs, b"{}")
            rep = await nc.request(subject, b"{}", headers=hdrs, timeout=4)
            if rep.headers.get("alter-status") == "denied":
                return
            await asyncio.sleep(1)
        raise SystemExit("old pass still accepted after 30 s")
    finally:
        await nc.close()

asyncio.run(main())
PY

delete_instance() {
  del_code=$(curl -ks -b "$jar" -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' -X DELETE -d "{\"confirm\":\"$1\"}" "$base/api/instances/$1")
  [ "$del_code" = 204 ] || fail "delete $1: HTTP $del_code"
}

# The demo depends on probe-a for real SDK calls and probe-b for the test places.
# shellcheck source=tools/acceptance/demo.sh
. "$here/acceptance/demo.sh"

# Leave the approved mailbox rule in the encrypted snapshot.
# shellcheck source=tools/acceptance/raw.sh
. "$here/acceptance/raw.sh"

# shellcheck source=tools/acceptance/ai.sh
. "$here/acceptance/ai.sh"

# Step 8: updates, rollback, dead letters and encrypted snapshots.
# shellcheck source=tools/acceptance/step8.sh
. "$here/acceptance/step8.sh"

echo "acceptance test passed"
