# Sourced after registering a clean installation in tools/acceptance.sh.
out=${STAGE1_REPORT:-"$tmpdir/results"}
mkdir -p "$out"
phase() {
  printf '%s\n' "$1" > "$tmpdir/next"
  mv "$tmpdir/next" "$tmpdir/phase"
  echo "Stage 1: $1"
}
phase registration
python3 "$stage/metrics.py" "$i" "$r_install" "$tmpdir" &
meter_pid=$!
python3 "$stage/run.py" "$tmpdir" "$i" "$base" "$ui_base" before || fail "initial mail scenario"

# Keep the encrypted archive, registry, external mailboxes and test API only.
phase restore
"$here/dev-down.sh" "$i" >/dev/null
remove_module_images || fail "remove module images"
while read -r image_tag image_ref; do
  if docker image inspect "$image_ref" >/dev/null 2>&1; then
    fail "still cached: $image_tag"
  fi
done < "$tmpdir/images"
r_port=$((port + 10))
r_ui_port=$((port + 11))
r_base=https://localhost:$r_port
r_ui_base=https://localhost:$r_ui_port
docker pause "$test_mail" >/dev/null
printf '%s\n' "another long passphrase here" | "$here/dev-restore.sh" \
  "$tag" "$tmpdir/snap.tar" "$r_install" "$r_port" "$r_ui_port" >/dev/null
wait_for 45 curl -ksf "$r_base/api/health" || fail "restored core startup"
curl -ksf -c "$jar" -o /dev/null -X POST "$r_base/api/login" \
  -H 'Content-Type: application/json' -d '{"login":"alice","password":"correct horse battery staple"}'
python3 "$stage/run.py" "$tmpdir" "$r_install" "$r_base" "$r_ui_base" after || fail "restored mail scenario"
touch "$tmpdir/stop"
result=0
wait "$meter_pid" || result=$?
meter_pid=""
cp "$tmpdir/samples.csv" "$tmpdir/summary.json" "$tmpdir/checks.json" "$out/"
[ "$result" = 0 ] || fail "resource measurements"
echo "stage 1 acceptance passed"
