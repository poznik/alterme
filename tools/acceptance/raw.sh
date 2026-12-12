# Sourced by tools/acceptance.sh on an isolated installation.
echo "Checking raw source settings and owner isolation"
api /api/catalog/collector-imap/1.0.0 > "$tmpdir/mail-manifest" || fail "IMAP catalog entry"
grep -q 'без ограничения адресов' "$tmpdir/mail-manifest" || fail "missing IMAP network consent"
raw_rights=$(api /api/catalog/raw/1.0.0 | python3 -c 'import json,sys; print(json.load(sys.stdin)["rights_sha256"])')
raw_request=$(printf '{"module":"raw","version":"1.0.0","name":"archive","config":{},"secrets":{},"rights_sha256":"%s"}' "$raw_rights")
status=$(curl -ks -b "$jar" -o "$tmpdir/raw-install" -w '%{http_code}' \
  -H 'Content-Type: application/json' -X POST -d "$raw_request" "$base/api/instances")
[ "$status" = 202 ] || fail "install raw: HTTP $status"
wait_for 120 instance_ok archive || fail "raw did not become healthy"

# Discover one folder through the store. A real mailbox belongs to the IMAP test.
docker exec -i "$i-mod-archive" python - <<'PY' || fail "raw discovery"
import asyncio
from pathlib import Path
from alterme import instance
from psycopg.conninfo import make_conninfo
from store import Store

db = instance.load().database()
db["dbname"] = db.pop("database")
store = Store(make_conninfo(**db), Path("/data"))
rule = asyncio.run(store.check_source("mail", {"key":"inbox", "kind":"folder", "title":"Inbox"}))
assert rule["mode"] == "pending"
PY

raw_url="$ui_base/ui/archive/sources"
curl -kfs -b "$jar" "$raw_url" > "$tmpdir/raw-page" || fail "raw owner page"
python3 - "$tmpdir/raw-page" > "$tmpdir/raw-fields" <<'PY' || fail "raw form fields"
from html.parser import HTMLParser
from pathlib import Path
from urllib.parse import urlencode
import sys

class FirstForm(HTMLParser):
    def __init__(self):
        super().__init__()
        self.fields = {}
        self.done = False
    def handle_endtag(self, tag):
        if tag == "form":
            self.done = True
    def handle_starttag(self, tag, attrs):
        fields = dict(attrs)
        if not self.done and tag == "input" and fields.get("type") == "hidden":
            self.fields.setdefault(fields["name"], fields["value"])

page = Path(sys.argv[1]).read_text(encoding="utf-8")
assert 'value="read:family"' in page and 'value="read:kids"' in page and 'Inbox' in page
parser = FirstForm()
parser.feed(page)
assert set(parser.fields) == {"_csrf", "id", "revision"}
print(urlencode({**parser.fields, "rule":"read:family"}), end="")
PY
status=$(curl -ks -o /dev/null -w '%{http_code}' -b "$jar" -H "Origin: $ui_base" \
  --data 'rule=read:family' "$raw_url")
[ "$status" = 403 ] || fail "raw accepted a form without a token"
curl -kfs -b "$jar" -H "Origin: $ui_base" --data-binary "@$tmpdir/raw-fields" "$raw_url" \
  > "$tmpdir/raw-result" || fail "raw rule update"
grep -q 'Правило сохранено' "$tmpdir/raw-result" || fail "raw rule was not saved"
curl -kfs -b "$jar" "$raw_url" > "$tmpdir/raw-page" || fail "raw owner reload"
grep -q 'Читаем · family · по правилу ящика' "$tmpdir/raw-page" || fail "raw inherited rule"
gate_post POST '{}' /api/canary > "$tmpdir/raw-canary"
python3 - "$tmpdir/raw-canary" <<'PY' || fail "raw live canary"
import json, sys
with open(sys.argv[1]) as f:
    check = json.load(f)
assert any(o["instance"] == "archive" and o["status"] == "ok" for o in check["owners"])
PY
