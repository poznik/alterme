# Sourced by tools/acceptance.sh once the Gate and probe instances are ready.

demo_version() {
  case "$1" in
    demo-v10) echo 1.0.0 ;;
    demo-v11) echo 1.1.0 ;;
    demo-v20) echo 2.0.0 ;;
    *) return 1 ;;
  esac
}

demo_install_request() {
  python3 - "$@" <<'PY'
import json
import sys

name, version, title, rights = sys.argv[1:]
print(json.dumps({
    "module": "demo", "version": version, "name": name, "config": {"title": title},
    "secrets": {"signing_key": "accept-demo-signing-key"}, "rights_sha256": rights,
}))
PY
}

demo_check() {
  docker exec -i "$i-mod-probe-a" python3 - "$@" <<'PY'
import asyncio
import json
import sys

import nats
from alterme import envelope, instance


async def main():
    inst = instance.load()
    body = {"target": sys.argv[1]}
    if len(sys.argv) > 2:
        body["saved"] = json.loads(sys.argv[2])
    nc = await nats.connect(
        inst.nats_url, nkeys_seed=str(inst.creds), inbox_prefix=f"_INBOX.{inst.name}"
    )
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

demo_page() {
  curl -ksf -b "$jar" -D "$tmpdir/demo-headers" -o "$tmpdir/demo-page" "$ui_base/ui/$1/" || return 1
  python3 - "$tmpdir" "$2" "$3" <<'PY'
from html.parser import HTMLParser
from pathlib import Path
import re
import sys


class Page(HTMLParser):
    def handle_starttag(self, tag, attrs):
        assert tag not in {"script", "form"}, tag


folder, version, title = sys.argv[1:]
headers = (Path(folder) / "demo-headers").read_text(encoding="iso-8859-1").splitlines()
policies = [
    {part.strip() for part in header.partition(":")[2].split(";")}
    for header in headers if header.lower().startswith("content-security-policy:")
]
required = {"sandbox", "default-src 'none'", "form-action 'none'", "base-uri 'none'", "frame-ancestors 'none'"}
assert any(required <= policy for policy in policies), policies
assert all(rule == "script-src 'none'" for policy in policies for rule in policy
           if rule.startswith(("script-src ", "script-src-elem ", "script-src-attr "))), policies
html = (Path(folder) / "demo-page").read_text(encoding="utf-8")
Page().feed(html)
assert title in html and re.search(r"(?<![\d.])" + re.escape(version) + r"(?![\d.])", html), html
assert html.count("исправно") == 3, html
for private in ("demo private", "demo attachment fixture", "accept-demo-signing-key"):
    assert private not in html, html
PY
}

demo_stopped() {
  [ "$(docker inspect -f '{{.State.Running}}' "$i-mod-$1")" = false ]
}

echo "Checking demo catalog, permissions, RPC, UI and persistence"
for demo_name in $demo_instances; do
  version=$(demo_version "$demo_name")
  api "/api/catalog/demo/$version" > "$tmpdir/demo-$version.json" || fail "demo $version missing from the catalog"
done

python3 - "$tmpdir" "$reg_host" <<'PY' || fail "demo catalog rights or image references"
import json
from pathlib import Path
import re
import sys

folder, registry = sys.argv[1:]
entries = []
for version in ("1.0.0", "1.1.0", "2.0.0"):
    entry = json.loads((Path(folder) / f"demo-{version}.json").read_text(encoding="utf-8"))
    assert entry["manifest"]["version"] == version
    assert re.fullmatch(re.escape(registry) + r"/alterme-demo@sha256:[0-9a-f]{64}",
                        entry["manifest"]["image"]), entry["manifest"]
    assert re.fullmatch(r"[0-9a-f]{64}", entry["rights_sha256"]), entry
    entries.append(entry)
original, tags, updates = entries
assert original["rights"] == tags["rights"]
assert original["rights_sha256"] == tags["rights_sha256"] != updates["rights_sha256"]
added = [line for line in updates["rights"] if line not in tags["rights"]]
assert len(added) == 1 and added[0]["kind"] == "provides.events", added
assert "demo.updated.v1" in added[0]["text"], added
assert [line for line in updates["rights"] if line not in added] == tags["rights"]
PY

# Supply the old digest alongside otherwise valid 2.0 install parameters.
old_rights=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["rights_sha256"])' < "$tmpdir/demo-1.0.0.json")
req=$(demo_install_request demo-v20 2.0.0 "Notebook 2.0.0" "$old_rights")
status=$(curl -ks -b "$jar" -o "$tmpdir/demo-install" -w '%{http_code}' \
  -H 'Content-Type: application/json' -X POST -d "$req" "$base/api/instances")
if [ "$status" != 400 ] || ! grep -q 'список прав устарел' "$tmpdir/demo-install"; then
  fail "unexpected response to stale demo 2.0 consent: HTTP $status $(cat "$tmpdir/demo-install")"
fi

status=$(gate_post POST '{"id":"m_demo","name":"Ева","read":["family","work"],"write":["family","work"],"acts":[]}' /api/members -o /dev/null -w '%{http_code}')
[ "$status" = 201 ] || fail "create m_demo: HTTP $status"
status=$(gate_post POST '{"id":"pl_demo_full","title":"Полный доступ","channel":"probe-b","address":"room:2","assistant":"probe-a","write":["family","work"],"members":["m_bob","m_demo"]}' /api/places -o /dev/null -w '%{http_code}')
[ "$status" = 201 ] || fail "create pl_demo_full: HTTP $status"
status=$(gate_post POST '{"id":"pl_demo_blind","title":"Ограниченное чтение","channel":"probe-b","address":"room:3","assistant":"probe-a","write":["family","work"],"members":["m_alice","m_demo"]}' /api/places -o /dev/null -w '%{http_code}')
[ "$status" = 201 ] || fail "create pl_demo_blind: HTTP $status"

demo_verify_owner() {
  gate_post POST '{}' /api/canary > "$tmpdir/demo-canary"
  python3 - "$tmpdir/demo-canary" "$demo_name" <<'PY' || fail "demo canary: $(cat "$tmpdir/demo-canary")"
import json
from pathlib import Path
import sys

path, target = sys.argv[1:]
body = json.loads(Path(path).read_text(encoding="utf-8"))
assert body["status"] == "ok", body
owners = {entry["instance"]: entry["status"] for entry in body["owners"]}
assert owners.get(target) == "ok", owners
PY
}

demo_verify_web() {
  docker exec -i "$i-mod-probe-a" python3 - "$i-mod-demo-v20" <<'PY' || fail "direct unsigned demo HTTP must return 403"
import sys
import urllib.error
import urllib.request

try:
    urllib.request.urlopen(f"http://{sys.argv[1]}:8080/", timeout=5)
except urllib.error.HTTPError as error:
    assert error.code == 403, error
else:
    raise AssertionError("unsigned direct request succeeded")
PY

  started_before=$(docker inspect -f '{{.State.StartedAt}}' "$i-mod-demo-v20")
  cfg_resp=$(api_post PUT '{"config":{"title":"Reloaded notebook"}}' /api/instances/demo-v20/config)
  printf '%s\n' "$cfg_resp" | grep -q '"restarted":false' || fail "demo title update restarted container: $cfg_resp"
  wait_for 15 demo_page demo-v20 2.0.0 "Reloaded notebook" || fail "demo title did not reload"
  started_after=$(docker inspect -f '{{.State.StartedAt}}' "$i-mod-demo-v20")
  [ "$started_before" = "$started_after" ] || fail "demo restarted on title update"
}

demo_install() {
  rights=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["rights_sha256"])' < "$tmpdir/demo-$2.json")
  req=$(demo_install_request "$1" "$2" "Notebook $1" "$rights")
  status=$(curl -ks -b "$jar" -o "$tmpdir/demo-install" -w '%{http_code}' \
    -H 'Content-Type: application/json' -X POST -d "$req" "$base/api/instances")
  [ "$status" = "${3:-202}" ] || fail "install $1: HTTP $status $(cat "$tmpdir/demo-install")"
}

for demo_name in $demo_instances; do
  echo "Checking $demo_name"
  demo_install "$demo_name" "$(demo_version "$demo_name")"
  wait_for 150 instance_ok "$demo_name" || fail "$demo_name not ok: $(api "/api/instances/$demo_name" || true)"
  demo_check "$demo_name" > "$tmpdir/$demo_name-note.json" || fail "$demo_name SDK scenarios failed"
  demo_page "$demo_name" "$(demo_version "$demo_name")" "Notebook $demo_name" || fail "$demo_name signed UI"
  demo_verify_owner
  if [ "$demo_name" = demo-v20 ]; then demo_verify_web; fi
  started_before=$(docker inspect -f '{{.State.StartedAt}}' "$i-mod-$demo_name")
  curl -ksf -b "$jar" -X POST "$base/api/instances/$demo_name/stop" >/dev/null || fail "stop $demo_name"
  wait_for 30 demo_stopped "$demo_name" || fail "$demo_name did not stop"
  curl -ksf -b "$jar" -X POST "$base/api/instances/$demo_name/start" >/dev/null || fail "start $demo_name"
  wait_for 150 instance_ok "$demo_name" || fail "$demo_name did not recover after restart"
  started_after=$(docker inspect -f '{{.State.StartedAt}}' "$i-mod-$demo_name")
  [ "$started_before" != "$started_after" ] || fail "$demo_name did not restart"
  demo_check "$demo_name" "$(cat "$tmpdir/$demo_name-note.json")" >/dev/null || fail "$demo_name data did not survive restart"
done

# Read all health states from one response, including both probes.
demo_group_ok() {
  api /api/instances > "$tmpdir/demo-group.json" || return 1
  python3 - "$tmpdir/demo-group.json" "$demo_instances" "$1" <<'PY'
import json
import sys

with open(sys.argv[1]) as source:
    rows = json.load(source)["instances"]
expected = {"probe-a": "probe", "probe-b": "probe-net"}
expected.update(dict.fromkeys(sys.argv[2].split(), "demo"))
assert len(rows) == len(expected) == int(sys.argv[3]) + 2, rows
assert {row["name"]: row["module"] for row in rows} == expected, rows
for row in rows:
    assert (row["phase"], row["state"], row["status"]) == ("ready", "running", "ok"), row
PY
}

echo "Проверка 15 блокнотов и двух проб на штатной установке"
# Limit concurrent starts on small CI runners. Keep the three tested versions.
for batch in 1 2 3 4; do
  for slot in 1 2 3; do
    demo_name=demo-extra-$batch-$slot
    demo_instances="$demo_instances $demo_name"
    demo_install "$demo_name" 2.0.0
  done
  wait_for 150 demo_group_ok "$((3 + 3 * batch))" || fail "demo batch $batch: $(cat "$tmpdir/demo-group.json")"
done

demo_install demo-extra-4-3 2.0.0 409
grep -q '"error":"conflict"' "$tmpdir/demo-install" || fail "duplicate name: $(cat "$tmpdir/demo-install")"
delete_instance demo-extra-4-3
demo_install demo-extra-4-3 2.0.0
wait_for 150 demo_group_ok 15 || fail "demo reinstall: $(cat "$tmpdir/demo-group.json")"
for demo_name in $demo_instances; do
  delete_instance "$demo_name"
done
