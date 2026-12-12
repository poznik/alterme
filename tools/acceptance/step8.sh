# Sourced by tools/acceptance.sh once demo.sh has finished.

echo "Checking Step 8: updates, rollback, dead letters and encrypted snapshots"

instance_version_ok() {
  api "/api/instances/$1" | python3 -c '
import json, sys
d = json.load(sys.stdin)
sys.exit(0 if d.get("phase") == "ready" and d.get("status") == "ok" and d.get("version") == sys.argv[1] else 1)
' "$2"
}

demo_check_ver() {
  _dc_ctr=$1 _dc_target=$2 _dc_ver=$3 _dc_saved=${4:-}
  docker exec -i "$_dc_ctr" python3 - "$_dc_target" "$_dc_ver" "$_dc_saved" <<'PY'
import asyncio, json, sys, nats
from alterme import envelope, instance

async def main():
    inst = instance.load()
    body = {"target": sys.argv[1], "version": sys.argv[2]}
    if sys.argv[3]:
        body["saved"] = json.loads(sys.argv[3])
    nc = await nats.connect(inst.nats_url, nkeys_seed=str(inst.creds), inbox_prefix=f"_INBOX.{inst.name}")
    try:
        reply = await nc.request(
            f"rpc.probe.v1.demo.check.{inst.name}", envelope.encode_body(body),
            headers=envelope.build(instance=inst.name, type="probe.demo.check.v1"), timeout=60,
        )
        assert reply.headers.get("alter-status") == "ok", reply.data
        print(reply.data.decode())
    finally:
        await nc.close()

asyncio.run(main())
PY
}

# 1. Module updates (1.0.0 -> 1.1.0 -> 2.0.0) and rollback (-> 1.1.0) on demo-up.
rights_10=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["rights_sha256"])' < "$tmpdir/demo-1.0.0.json")
rights_20=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["rights_sha256"])' < "$tmpdir/demo-2.0.0.json")

req_up=$(demo_install_request demo-up 1.0.0 "Notebook demo-up" "$rights_10")
status=$(curl -ks -b "$jar" -o "$tmpdir/demo-up-install" -w '%{http_code}' \
  -H 'Content-Type: application/json' -X POST -d "$req_up" "$base/api/instances")
[ "$status" = 202 ] || fail "install demo-up 1.0.0: HTTP $status $(cat "$tmpdir/demo-up-install")"
wait_for 150 instance_version_ok demo-up 1.0.0 || fail "demo-up 1.0.0 not ok: $(api /api/instances/demo-up || true)"
demo_check_ver "$i-mod-probe-a" demo-up 1.0.0 > "$tmpdir/demo-up-note10.json" || fail "demo-up 1.0.0 SDK scenarios failed"
wait_for 30 demo_page demo-up 1.0.0 "Notebook demo-up" || fail "demo-up 1.0.0 signed UI"

api /api/instances/demo-up/updates > "$tmpdir/demo-up-updates.json" || fail "fetch demo-up updates"
python3 - "$tmpdir/demo-up-updates.json" <<'PY' || fail "unexpected demo-up updates list"
import json, sys
from pathlib import Path

updates = {u["version"]: u for u in json.loads(Path(sys.argv[1]).read_text())["updates"]}
assert set(updates) == {"1.1.0", "2.0.0"}, updates
assert updates["1.1.0"]["needs_consent"] is False, updates["1.1.0"]
assert updates["1.1.0"]["diff"]["expanded"] is False, updates["1.1.0"]
assert updates["2.0.0"]["needs_consent"] is True, updates["2.0.0"]
assert updates["2.0.0"]["diff"]["expanded"] is True, updates["2.0.0"]
assert updates["2.0.0"]["diff"]["major_bump"] is True, updates["2.0.0"]
assert any("demo.updated.v1" in line["text"] for line in updates["2.0.0"]["diff"]["added"]), updates["2.0.0"]
PY

# 1.0.0 -> 1.1.0 without re-consent.
status=$(curl -ks -b "$jar" -o "$tmpdir/demo-up-u11" -w '%{http_code}' \
  -H 'Content-Type: application/json' -X POST -d '{"version":"1.1.0"}' "$base/api/instances/demo-up/update")
[ "$status" = 202 ] || fail "update demo-up to 1.1.0: HTTP $status $(cat "$tmpdir/demo-up-u11")"
wait_for 180 instance_version_ok demo-up 1.1.0 || fail "demo-up 1.1.0 not ok: $(api /api/instances/demo-up || true)"
wait_for 30 demo_page demo-up 1.1.0 "Notebook demo-up" || fail "demo-up 1.1.0 signed UI"
note10_with_tags=$(python3 -c 'import json,sys; d=json.load(sys.stdin); d["tags"]=[]; print(json.dumps(d))' < "$tmpdir/demo-up-note10.json")
demo_check_ver "$i-mod-probe-a" demo-up 1.1.0 "$note10_with_tags" >/dev/null || fail "demo-up 1.0.0 note did not survive update to 1.1.0"
demo_check_ver "$i-mod-probe-a" demo-up 1.1.0 > "$tmpdir/demo-up-note11.json" || fail "demo-up 1.1.0 SDK scenarios failed"

# 1.1.0 -> 2.0.0 must reject stale rights_sha256 with 409 rights_changed.
status=$(curl -ks -b "$jar" -o "$tmpdir/demo-up-u20-stale" -w '%{http_code}' \
  -H 'Content-Type: application/json' -X POST \
  -d "{\"version\":\"2.0.0\",\"rights_sha256\":\"$rights_10\"}" \
  "$base/api/instances/demo-up/update")
[ "$status" = 409 ] || fail "expected 409 for stale update consent, got HTTP $status $(cat "$tmpdir/demo-up-u20-stale")"
grep -q '"rights_changed"' "$tmpdir/demo-up-u20-stale" || fail "expected rights_changed error: $(cat "$tmpdir/demo-up-u20-stale")"

# 1.1.0 -> 2.0.0 with updated consent.
status=$(curl -ks -b "$jar" -o "$tmpdir/demo-up-u20" -w '%{http_code}' \
  -H 'Content-Type: application/json' -X POST \
  -d "{\"version\":\"2.0.0\",\"rights_sha256\":\"$rights_20\"}" \
  "$base/api/instances/demo-up/update")
[ "$status" = 202 ] || fail "update demo-up to 2.0.0: HTTP $status $(cat "$tmpdir/demo-up-u20")"
wait_for 180 instance_version_ok demo-up 2.0.0 || fail "demo-up 2.0.0 not ok: $(api /api/instances/demo-up || true)"
wait_for 30 demo_page demo-up 2.0.0 "Notebook demo-up" || fail "demo-up 2.0.0 signed UI"
demo_check_ver "$i-mod-probe-a" demo-up 2.0.0 "$(cat "$tmpdir/demo-up-note11.json")" >/dev/null || fail "demo-up data did not survive update to 2.0.0"
demo_check_ver "$i-mod-probe-a" demo-up 2.0.0 >/dev/null || fail "demo-up 2.0.0 SDK scenarios failed"

# Check backups list and roll back to 1.1.0.
api /api/instances/demo-up/backups > "$tmpdir/demo-up-backups.json" || fail "fetch demo-up backups"
backup_11=$(python3 - "$tmpdir/demo-up-backups.json" <<'PY' || fail "unexpected demo-up backups list"
import json, sys
from pathlib import Path

backups = json.loads(Path(sys.argv[1]).read_text())["backups"]
assert [b["version"] for b in backups] == ["1.1.0", "1.0.0"], backups
assert backups[0]["has_db"] and backups[0]["has_volume"], backups[0]
print(backups[0]["id"])
PY
)

status=$(curl -ks -b "$jar" -o "$tmpdir/demo-up-rb" -w '%{http_code}' \
  -H 'Content-Type: application/json' -X POST \
  -d "{\"backup_id\":\"$backup_11\"}" \
  "$base/api/instances/demo-up/rollback")
[ "$status" = 202 ] || fail "rollback demo-up to 1.1.0: HTTP $status $(cat "$tmpdir/demo-up-rb")"
wait_for 180 instance_version_ok demo-up 1.1.0 || fail "demo-up did not roll back to 1.1.0: $(api /api/instances/demo-up || true)"
wait_for 30 demo_page demo-up 1.1.0 "Notebook demo-up" || fail "demo-up signed UI after rollback"
demo_check_ver "$i-mod-probe-a" demo-up 1.1.0 "$(cat "$tmpdir/demo-up-note11.json")" >/dev/null || fail "demo-up data did not survive rollback"

# 2. Dead letters: capture, metadata-only listing, replay, discard.
replay_id=$(docker exec -i "$i-mod-probe-a" python3 - <<'PY' || fail "seed dead letters via NATS"
import asyncio
import json
import nats
from alterme import envelope, instance

async def main():
    inst = instance.load()
    nc = await nats.connect(inst.nats_url, nkeys_seed=str(inst.creds), inbox_prefix=f"_INBOX.{inst.name}")
    js = nc.jetstream()
    try:
        # 1) Forged ce-source triggers probe-b SDK envelope rejection -> DEAD_LETTER (reason=envelope).
        bad_hdrs = {
            "ce-specversion": "1.0",
            "ce-id": "dlq-envelope-test-1",
            "ce-type": "probe.pinged.v1",
            "ce-source": "alterme://forged",
            "ce-time": "2026-12-11T12:00:00Z",
            "content-type": "application/json",
            "Nats-Msg-Id": "dlq-envelope-test-1",
        }
        await js.publish("evt.probe.pinged.v1.probe-a", b'{"target":"probe-b"}', headers=bad_hdrs)

        # 2) Replayable max_deliveries dead letter emitted for probe-a with a valid SDK envelope.
        replay_body = json.dumps({
            "target": "probe-b",
            "dlq_marker": "replayed-ok",
            "secret_body_canary": "DO_NOT_LEAK_IN_UI",
        }).encode()
        orig_subject = "evt.probe.pinged.v1.probe-a"
        replay_hdrs = envelope.build(instance=inst.name, type="probe.pinged.v1")
        replay_id = replay_hdrs["ce-id"]
        replay_hdrs.update({
            "Nats-Msg-Id": f"dl-{replay_id}-probe-b",
            "alter-dl-subject": orig_subject,
            "alter-dl-stream": "EVT_probe",
            "alter-dl-seq": "1",
            "alter-dl-consumer": "probe-b--probe.pinged.v1",
            "alter-dl-deliveries": "5",
            "alter-dl-reason": "max_deliveries",
            "alter-dl-error": "MaxDeliveries",
        })
        await js.publish(f"evt.sys.dead-letter.v1.{inst.name}", replay_body, headers=replay_hdrs)
        print(replay_id)
    finally:
        await nc.close()

asyncio.run(main())
PY
)
[ -n "$replay_id" ] || fail "missing replay_id"

dlq_captured() {
  api /api/dead-letters > "$tmpdir/dlq.json" || return 1
  grep -q 'dlq-envelope-test-1' "$tmpdir/dlq.json" && grep -q "$replay_id" "$tmpdir/dlq.json"
}
wait_for 30 dlq_captured \
  || fail "dead letters not captured: $(cat "$tmpdir/dlq.json" 2>/dev/null || true)"

if grep -qE 'DO_NOT_LEAK_IN_UI|replayed-ok' "$tmpdir/dlq.json"; then
  fail "dead-letters API exposed message body: $(cat "$tmpdir/dlq.json")"
fi

eval "$(python3 - "$tmpdir/dlq.json" "$replay_id" <<'PY' || fail "parse dead-letters list"
import json, sys
from pathlib import Path

items = json.loads(Path(sys.argv[1]).read_text())["items"]
by_id = {x["id"]: x for x in items}
env = by_id["dlq-envelope-test-1"]
rep = by_id[sys.argv[2]]
assert env["reason"] == "envelope", env
assert rep["reason"] == "max_deliveries", rep
print(f"env_seq={env['seq']} replay_seq={rep['seq']}")
PY
)"

status=$(curl -ks -b "$jar" -o "$tmpdir/dlq-retry" -w '%{http_code}' -X POST "$base/api/dead-letters/$replay_seq/retry")
[ "$status" = 204 ] || fail "retry dead letter $replay_seq: HTTP $status $(cat "$tmpdir/dlq-retry")"

check_probe_ping() {
  _pp_ctr=$1 _pp_target=$2 _pp_field=$3 _pp_expected=$4
  docker exec -i "$_pp_ctr" python3 - "$_pp_target" "$_pp_field" "$_pp_expected" <<'PY'
import asyncio, json, sys, nats
from alterme import envelope, instance

target, field, expected = sys.argv[1:]

async def main():
    inst = instance.load()
    nc = await nats.connect(inst.nats_url, nkeys_seed=str(inst.creds), inbox_prefix=f"_INBOX.{inst.name}")
    try:
        subject = f"rpc.probe.v1.ping.{target}"
        hdrs = envelope.build(instance=inst.name, type="probe.ping.v1")
        rep = await nc.request(subject, b"{}", headers=hdrs, timeout=5)
        assert rep.headers.get("alter-status") == "ok", rep.data
        data = json.loads(rep.data.decode())
        val = data.get(field)
        if expected == "true":
            assert val is True, data
        else:
            assert val == expected, data
    finally:
        await nc.close()

asyncio.run(main())
PY
}

wait_for 30 check_probe_ping "$i-mod-probe-a" probe-b dlq_marker replayed-ok \
  || fail "replayed dead letter was not delivered to probe-b"

# Both probe-a and probe-b log dlq-envelope-test-1 (since both subscribe to evt.probe.pinged.v1.*).
env_seqs=$(api /api/dead-letters | python3 -c '
import json, sys
for x in json.load(sys.stdin)["items"]:
    assert x["id"] == "dlq-envelope-test-1", x
    print(x["seq"])
')
[ -n "$env_seqs" ] || fail "expected dlq-envelope-test-1 entries before discard"
for s in $env_seqs; do
  status=$(curl -ks -b "$jar" -o /dev/null -w '%{http_code}' -X DELETE "$base/api/dead-letters/$s")
  [ "$status" = 204 ] || fail "discard dead letter $s: HTTP $status"
done
api /api/dead-letters | grep -q '"items":\[\]' || fail "dead-letters not empty after retry+discard: $(api /api/dead-letters)"

# 3. Encrypted snapshot and refused restores.
status=$(curl -ks -b "$jar" -o "$tmpdir/snap-start" -w '%{http_code}' -X POST "$base/api/snapshots")
[ "$status" = 202 ] || fail "start snapshot: HTTP $status $(cat "$tmpdir/snap-start")"

snapshot_done() {
  api /api/snapshots > "$tmpdir/snaps.json" || return 1
  python3 - "$tmpdir/snaps.json" <<'PY'
import json, sys
from pathlib import Path

st = json.loads(Path(sys.argv[1]).read_text())
assert st.get("running") is False
assert not st.get("last_error"), st.get("last_error")
assert len(st.get("snapshots", [])) >= 1
PY
}
wait_for 180 snapshot_done || fail "snapshot did not complete: $(cat "$tmpdir/snaps.json" 2>/dev/null || true)"

snap_id=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["snapshots"][0]["id"])' < "$tmpdir/snaps.json")
curl -ksf -b "$jar" -o "$tmpdir/snap.tar" "$base/api/snapshots/$snap_id/download" || fail "download snapshot"

python3 - "$tmpdir/snap.tar" <<'PY' || fail "snapshot archive check failed"
import json, tarfile, sys
from pathlib import Path

raw = Path(sys.argv[1]).read_bytes()
for forbidden in (b"probe-a", b"probe-b", b"demo-up"):
    assert forbidden not in raw, f"plaintext instance name {forbidden!r} found in snapshot tar"

with tarfile.open(sys.argv[1], "r:") as tf:
    names = tf.getnames()
    assert "meta.json" in names and "payload.tar.gz.age" in names, names
    meta = json.loads(tf.extractfile("meta.json").read().decode())
    assert "kdf" in meta and meta.get("public_key") and meta.get("age_recipient"), meta
PY

r_port=$((port + 10))
r_ui_port=$((port + 11))
r_base=https://localhost:$r_port
r_ui_base=https://localhost:$r_ui_port
r_jar=$tmpdir/restore-cookies

# A valid snapshot must never replace an existing installation, even with
# the correct password. Check the original container and authenticated state.
original_core=$(docker inspect -f '{{.Id}}' "$i-core")
if printf '%s\n' "another long passphrase here" | "$here/dev-restore.sh" "$tag" "$tmpdir/snap.tar" "$i" "$r_port" "$r_ui_port" >"$tmpdir/restore-busy.log" 2>&1; then
  fail "dev-restore overwrote the source installation"
fi
grep -q 'Имя установки занято' "$tmpdir/restore-busy.log" || fail "unexpected occupied target error"
[ "$(docker inspect -f '{{.Id}}' "$i-core")" = "$original_core" ] || fail "source core replaced"
instance_version_ok demo-up 1.1.0 || fail "source session or demo lost after refused restore"

if printf '%s\n' "wrong snapshot passphrase here" | "$here/dev-restore.sh" "$tag" "$tmpdir/snap.tar" "$r_install" "$r_port" "$r_ui_port" >"$tmpdir/restore-bad.log" 2>&1; then
  fail "dev-restore must fail with wrong password"
fi
grep -q 'неверный пароль снимков' "$tmpdir/restore-bad.log" || fail "unexpected wrong password error"
"$here/dev-down.sh" "$r_install" --volumes >/dev/null || fail "tear down wrong password attempt"

# 4. Delete demo-up and confirm rollback backups directory was removed.
for module in probe-a probe-b demo-up archive; do
  docker container inspect -f '{{.Config.Image}}' "$i-mod-$module" > "$tmpdir/$module.image"
done
delete_instance archive
delete_instance demo-up
if docker run --rm -v "$i-backups:/backups:ro" python:3.12-slim test -e /backups/updates/demo-up; then
  fail "backup directory /backups/updates/demo-up left after instance delete"
fi

# Stop, start, logs, delete the remaining modules.
curl -ksf -b "$jar" -X POST "$base/api/instances/probe-a/stop" >/dev/null
wait_for 30 sh -c "curl -ksf -b '$jar' '$base/api/instances/probe-a' | grep -q '\"state\":\"stopped\"'" || fail "probe-a did not stop"
curl -ksf -b "$jar" -X POST "$base/api/instances/probe-a/start" >/dev/null
wait_for 30 sh -c "curl -ksf -b '$jar' '$base/api/instances/probe-a' | grep -q '\"state\":\"running\"'" || fail "probe-a did not start"
api "/api/instances/probe-a/logs?tail=50" | grep -q '"logs"' || fail "logs missing"

delete_instance probe-a
delete_instance probe-b

! docker ps -a --format '{{.Names}}' | grep -q "^$i-mod-" || fail "module containers left after delete"
! docker volume ls -q --filter "label=alterme.install=$i" | grep -q "^$i-mod-" || fail "module volumes left after delete"
mod_dbs=$(docker exec "$i-postgres" psql -U postgres -tAc "SELECT datname FROM pg_database WHERE datname LIKE 'mod_%'")
[ -z "$mod_dbs" ] || fail "module databases left after delete: $mod_dbs"
api /api/instances | grep -q '"instances":\[\]' || fail "instances list not empty after delete"
wait_for 15 sh -c "curl -ksf -b '$jar' '$ui_base/ui/gate/api/places' | grep -q '\"places\":\[\]'" || fail "places not cleaned up after channel delete"

# 5. Restore into a separate installation without any cached module images.
remove_module_images || fail "could not remove test images"
[ -s "$tmpdir/images" ] || fail "missing test image list"
while read -r image_tag image_ref; do
  if docker image inspect "$image_ref" >/dev/null 2>&1; then
    fail "still cached: $image_tag ($image_ref)"
  fi
done < "$tmpdir/images"
echo "Checking restore with an empty module image cache"

printf '%s\n' "another long passphrase here" | "$here/dev-restore.sh" "$tag" "$tmpdir/snap.tar" "$r_install" "$r_port" "$r_ui_port" >/dev/null \
  || fail "dev-restore with valid password failed"

wait_for 30 curl -ksf "$r_base/api/health" || fail "restored core did not answer"
r_login=$(curl -ks -c "$r_jar" -o "$tmpdir/restore-login" -w '%{http_code}' -X POST "$r_base/api/login" \
  -H 'Content-Type: application/json' -d '{"login":"alice","password":"correct horse battery staple"}')
[ "$r_login" = 200 ] || fail "login on restored core: HTTP $r_login $(cat "$tmpdir/restore-login")"

r_api() { curl -ksf -b "$r_jar" "$r_base$1"; }
r_gate_api() { curl -ksf -b "$r_jar" "$r_ui_base/ui/gate$1"; }
r_comp_ready() {
  r_api /api/components | tr '{' '\n' | grep "\"name\":\"$1\"" | grep '"state":"running"' | grep -q '"health":"healthy"'
}
r_inst_ok() {
  r_api "/api/instances/$1" | python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d["phase"] == "ready" and d["status"] == "ok" and not d.get("pending_restored")
'
}
r_restore_state() {
  r_api /api/instances/probe-a | python3 -c '
import json, sys
d = json.load(sys.stdin)
state, message = sys.argv[1:]
assert d["phase"] == "ready"
if state == "failing":
    assert d.get("pending_restored") is True
else:
    assert "pending_restored" not in d
    assert d["status"] == state
    assert all(c["status"] == "ok" for c in d["checks"] if c["name"] != "restore")
check = next(c for c in d["checks"] if c["name"] == "restore")
assert (check["status"], check["message"]) == (state, message)
' "$1" "$2"
}
r_restore_job() {
  docker exec -i "$r_install-mod-probe-a" python3 - "$1" <<'PY'
import re, sys
from pathlib import Path

key = Path("/data/first-restore").read_text(encoding="ascii")
assert re.fullmatch("[0-9a-f]{32}", key)
jobs = [p.name for p in Path("/data/restore-jobs").glob("*")]
assert jobs == ([] if sys.argv[1] == "none" else [f"{key}.{sys.argv[1]}"]), jobs
PY
}

wait_for 180 r_comp_ready nats || fail "restored NATS not healthy"
wait_for 180 r_comp_ready postgres || fail "restored Postgres not healthy"
wait_for 120 r_comp_ready gate || fail "restored Gate not healthy"
wait_for 150 r_restore_state failing "Ошибка приёма задания" \
  || fail "Не видна ошибка до подтверждения: $(r_api /api/instances/probe-a || true)"
r_restore_job none || fail "Первый вызов должен сохранить только ключ восстановления"
docker exec "$r_install-mod-probe-a" touch /data/allow-restore || fail "Не удалось разрешить повтор"
wait_for 150 r_restore_state degraded "Идёт сверка" \
  || fail "Повтор не подтверждён во время сверки: $(r_api /api/instances/probe-a || true)"
r_restore_job running || fail "Ожидалось одно задание с исходным ключом"
wait_for 150 r_inst_ok probe-b || fail "restored probe-b not ok: $(r_api /api/instances/probe-b || true)"
wait_for 150 r_inst_ok demo-up || fail "restored demo-up not ok: $(r_api /api/instances/demo-up || true)"
wait_for 150 r_inst_ok archive || fail "restored raw not healthy"
for restored_module in probe-a probe-b demo-up archive; do
  restored_container="$r_install-mod-$restored_module"
  expected_image=$(cat "$tmpdir/$restored_module.image")
  [ "$(docker container inspect -f '{{.Config.Image}}' "$restored_container")" = "$expected_image" ] \
    || fail "restored $restored_module changed image"
  [ "$(docker container inspect -f '{{.RestartCount}}' "$restored_container")" = 0 ] \
    || fail "restored $restored_module crashed during startup"
done

docker restart "$r_install-mod-probe-a" >/dev/null || fail "Не удалось перезапустить probe-a"
wait_for 150 r_restore_state ok "Сверка завершена" \
  || fail "Сверка не завершилась после перезапуска: $(r_api /api/instances/probe-a || true)"
r_restore_job "done" || fail "После перезапуска ожидалось одно завершённое задание с исходным ключом"

r_gate_api /api/spheres | grep -q '"id":"kids"' || fail "restored Gate missing sphere kids"
r_gate_api /api/members | grep -q '"id":"m_alice"' || fail "restored Gate missing member m_alice"
r_gate_api /api/members | grep -q '"id":"m_bob"' || fail "restored Gate missing member m_bob"
r_gate_api /api/places | grep -q '"id":"pl_test"' || fail "restored Gate missing place pl_test"
r_gate_api /api/places | grep -q '"id":"pl_demo_full"' || fail "restored Gate missing place pl_demo_full"

curl -kfs -b "$r_jar" "$r_ui_base/ui/archive/sources" > "$tmpdir/restored-raw" \
  || fail "restored raw owner page"
grep -q 'Читаем · family · по правилу ящика' "$tmpdir/restored-raw" \
  || fail "raw lost the approved mailbox rule after restore"

# Verify restored demo-up retained its note and attachment in Postgres + volume.
demo_check_ver "$r_install-mod-probe-a" demo-up 1.1.0 "$(cat "$tmpdir/demo-up-note11.json")" >/dev/null || fail "restored demo-up data missing"

# Verify sys.<inst>.restored notification reached probe-a via on_restored.
wait_for 30 check_probe_ping "$r_install-mod-probe-b" probe-a restored true \
  || fail "probe-a did not receive sys.probe-a.restored on restored installation"

"$here/dev-down.sh" "$r_install" --volumes >/dev/null || fail "tear down alterme-restore"
