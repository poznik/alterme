# Sourced by tools/acceptance.sh. All prompts go to an offline test connector.
echo "Checking AI operations, permissions and hot policy reload"

ai_install() {
  ai_rights=$(api "/api/catalog/$1/1.0.0" | python3 -c 'import json,sys; print(json.load(sys.stdin)["rights_sha256"])')
  ai_body=$(printf '{"module":"%s","version":"1.0.0","name":"%s","config":{},"secrets":{},"rights_sha256":"%s"}' "$1" "$2" "$ai_rights")
  ai_status=$(curl -ks -b "$jar" -o "$tmpdir/ai-install" -w '%{http_code}' \
    -H 'Content-Type: application/json' -X POST -d "$ai_body" "$base/api/instances")
  [ "$ai_status" = 202 ] || fail "install $1: HTTP $ai_status"
  wait_for 120 instance_ok "$2" || fail "$2 did not become healthy"
}

ai_request() {
  docker exec -i "$i-mod-probe-a" python3 - "$1" <<'PY'
import asyncio, sys, nats
from alterme import envelope, instance

async def main():
    inst = instance.load()
    nc = await nats.connect(inst.nats_url, nkeys_seed=str(inst.creds), inbox_prefix=f"_INBOX.{inst.name}")
    try:
        body = {"op": "assistant.chat", "messages": [{"role":"user", "content":"Example"}]}
        subject = f"rpc.llm.v1.complete._from.{inst.name}.assistant.chat"
        for sphere, expected in (("family", sys.argv[1]), ("work", "denied")):
            headers = envelope.build(instance=inst.name, type="llm.complete.v1", spheres=[sphere])
            reply = await nc.request(subject, envelope.encode_body(body), headers=headers, timeout=5)
            assert reply.headers["alter-status"] == expected, (sphere, reply.headers["alter-status"])
            if expected == "ok":
                assert envelope.decode_body(reply.data)["provider"] == "model-a"
    finally:
        await nc.close()

asyncio.run(main())
PY
}

ai_install llm-fake model-a
ai_install ai-router router
api /api/instances/router > "$tmpdir/ai-registry" || fail "AI instance details"
python3 - "$tmpdir/ai-registry" <<'PY' || fail "AI registry"
import json, sys
with open(sys.argv[1]) as f:
    registry = json.load(f)["ai_registry"]
assert "probe" in registry["operations"]["assistant.chat"]
assert registry["providers"]["model-a"] == "llm-fake"
assert any(s["id"] == "family" for s in registry["spheres"])
PY

ai_request denied || fail "AI must deny an unconfigured route"
policy='{"config":{"providers":[{"instance":"model-a","spheres":["family"],"daily_requests":5}],"routes":[{"op":"assistant.chat","timeout_ms":3000,"max_tokens":128,"chain":[{"provider":"model-a","model":"test"}]}]}}'
api_post PUT "$policy" /api/instances/router/config | grep -q '"restarted":false' || fail "AI hot policy update"
ai_request ok || fail "AI permitted route or sphere check"
api_post PUT '{"config":{}}' /api/instances/router/config | grep -q '"restarted":false' || fail "AI policy reset"
ai_request denied || fail "AI route survived revocation"
. "$here/acceptance/chat.sh"
delete_instance router
delete_instance model-a
