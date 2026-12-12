# Sourced by ai.sh. The probe acts as a channel on the real restricted bus.
echo "Checking private and shared mail answers with the installed gate and registry"
api /api/catalog/channel-telegram/1.0.0 > /dev/null || fail "Telegram catalog entry"
ai_install assistant helper
chat_policy='{"config":{"providers":[{"instance":"model-a","spheres":["family","work"],"daily_requests":40}],"routes":[{"op":"assistant.chat","timeout_ms":5000,"max_tokens":1024,"chain":[{"provider":"model-a","model":"mail-test"}]}]}}'
api_post PUT "$chat_policy" /api/instances/router/config | grep -q '"restarted":false' || fail "chat policy"

chat_create() {
  result=$(gate_post POST "$2" "/api/$1" -o /dev/null -w '%{http_code}')
  [ "$result" = 201 ] || fail "chat $1: HTTP $result"
}
chat_create members '{"id":"m_chat_alice","name":"Алиса","read":["family","work"],"write":["family"],"acts":[],"accounts":[{"channel":"probe-b","account":"101"}]}'
chat_create members '{"id":"m_chat_bob","name":"Боб","read":["family"],"write":["family"],"acts":[],"accounts":[{"channel":"probe-b","account":"102"}]}'
chat_create places '{"id":"pl_chat_dm","title":"Личный чат","channel":"probe-b","address":"101","assistant":"helper","write":["family"],"members":["m_chat_alice"]}'
chat_create places '{"id":"pl_chat_group","title":"Семья","channel":"probe-b","address":"-201","assistant":"helper","write":["family"],"members":["m_chat_alice","m_chat_bob"]}'
docker exec -i "$i-mod-archive" python - < "$here/acceptance/chat_data.py" || fail "chat letters"

chat_answers() {
  docker exec -i "$i-mod-probe-b" python3 - <<'PY'
import asyncio, nats
from alterme import envelope, instance

async def main():
    inst = instance.load()
    nc = await nats.connect(inst.nats_url, nkeys_seed=str(inst.creds), inbox_prefix=f"_INBOX.{inst.name}")

    async def ask(place, address, text, expected="ok"):
        body = {"place":place, "member":"m_chat_alice", "account":"101", "address":address, "text":text}
        headers = envelope.build(instance=inst.name, type="assistant.message.v1")
        subject = f"rpc.assistant.v1.message._from.{inst.name}.helper"
        reply = await nc.request(subject, envelope.encode_body(body), headers=headers, timeout=15)
        assert reply.headers["alter-status"] == expected, (place, reply.headers["alter-status"])
        return envelope.decode_body(reply.data)

    try:
        await ask("pl_chat_dm", "-201", "Когда отчёт?", "denied")
        personal = await ask("pl_chat_dm", "101", "Когда отчёт?")
        assert "пятницу" in personal["text"] and "alterme://raw/records/" in personal["text"]
        shared = await ask("pl_chat_group", "-201", "Когда отчёт?")
        assert shared["spheres"] == ["family"]
        assert "пятницу" not in shared["text"] and "alterme://" not in shared["text"]
        family = await ask("pl_chat_group", "-201", "Когда поездка?")
        assert "субботу" in family["text"] and "alterme://raw/records/" in family["text"]
    finally:
        await nc.close()

asyncio.run(main())
PY
}

chat_answers || fail "chat answers"
docker stop "$i-core" >/dev/null
chat_answers || fail "chat with cached registry"
docker start "$i-core" >/dev/null
wait_for 30 curl -ksf "$base/api/health" || fail "core did not come back after chat"
wait_for 60 component_ready gate || fail "gate not ready after chat"
for name in helper router model-a archive probe-b; do
  wait_for 60 instance_ok "$name" || fail "$name not ready after chat"
done
for resource in places/pl_chat_dm places/pl_chat_group members/m_chat_alice members/m_chat_bob; do
  status=$(gate_post DELETE '{}' "/api/$resource" -o /dev/null -w '%{http_code}')
  [ "$status" = 204 ] || fail "delete $resource: HTTP $status"
done
delete_instance helper
