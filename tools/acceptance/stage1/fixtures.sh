# Sourced by acceptance.sh. Only the public certificate enters the test images.
stage="$here/acceptance/stage1"
export STAGE1_CA="$tmpdir/ca.pem"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=example.com' \
  -addext "subjectAltName=IP:$gw" -keyout "$tmpdir/key.pem" -out "$STAGE1_CA" 2>/dev/null
secret=$(openssl rand -hex 18)
openssl pkcs12 -export -in "$STAGE1_CA" -inkey "$tmpdir/key.pem" \
  -out "$tmpdir/mail.p12" -passout "pass:$secret"
chmod 644 "$tmpdir/mail.p12"
opts="-Dgreenmail.setup.test.imaps -Dgreenmail.hostname=0.0.0.0"
opts="$opts -Dgreenmail.users=alice:$secret@example.com,bob:$secret@example.com"
opts="$opts -Dgreenmail.tls.keystore.file=/tmp/mail.p12 -Dgreenmail.tls.keystore.password=$secret"
test_mail=$(docker create -p "$gw::3993" -e "GREENMAIL_OPTS=$opts" \
  greenmail/standalone:2.1.16@sha256:6922187fce3d4947e558f13e19f0902344506361f45aa765f952d42c0b508a3a)
docker cp "$tmpdir/mail.p12" "$test_mail":/tmp/mail.p12
docker start "$test_mail" >/dev/null
mail_port=$(docker port "$test_mail" 3993/tcp)
export STAGE1_MAIL_PORT=${mail_port##*:} STAGE1_MAIL_PASSWORD="$secret"
export STAGE1_HOST="$gw" STAGE1_MAIL="$test_mail"
PYTHONPATH="$here/acceptance/llm-fake" python3 "$stage/api.py" "$tmpdir" "$gw" &
tcp_pid=$!
wait_for 15 test -s "$tmpdir/http" || fail "offline API startup"
export STAGE1_API="$gw:$(cat "$tmpdir/http")"
