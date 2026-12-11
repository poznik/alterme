#!/bin/sh
# Restore an AlterMe installation from an encrypted snapshot archive and start it.
# Reads the snapshot password from stdin or ALTERME_SNAPSHOT_PASSWORD_FILE.
# Usage: tools/dev-restore.sh <image> <archive-path> [install-name] [port] [ui-port]
set -eu

image=${1:?image}
archive=${2:?archive}
i=${3:-alterme}
port=${4:-8443}
ui_port=${5:-$((port + 1))}
sock=${DOCKER_SOCKET:-/var/run/docker.sock}
gid=$(stat -c %g "$sock")
here=$(cd "$(dirname "$0")" && pwd)

archive_abs=$(cd "$(dirname "$archive")" && pwd)/$(basename "$archive")
test -f "$archive_abs" || { echo "archive not found: $archive" >&2; exit 1; }

label() { echo "--label alterme.install=$i --label alterme.role=$1"; }

# Refuse occupied targets before creating anything, even if the owner database
# is missing. Check names too: Docker silently reuses pre-existing named volumes.
case "$i" in
  -*|*[!a-z0-9-]*) echo "Недопустимое имя установки: $i" >&2; exit 1 ;;
esac
[ "${#i}" -le 32 ] || { echo "Слишком длинное имя установки" >&2; exit 1; }
containers=$(docker ps -a --format '{{.Names}} {{.Label "alterme.install"}}')
volumes=$(docker volume ls --format '{{.Name}} {{.Label "alterme.install"}}')
networks=$(docker network ls --format '{{.Name}} {{.Label "alterme.install"}}')
while read -r name owner; do
  case "$name" in
    "$i"|"$i"-core|"$i"-proxy|"$i"-backups|"$i"-instances|"$i"-gate|"$i"-internet|\
    "$i"-nats|"$i"-nats-conf|"$i"-postgres|"$i"-postgres-conf|"$i"-mod-*) ;;
    *) [ "$owner" = "$i" ] || continue ;;
  esac
  echo "Имя установки занято: $i. Выберите новое имя." >&2
  exit 1
done <<EOF
$containers
$volumes
$networks
EOF

for v in core proxy nats-conf postgres-conf instances backups; do
  docker volume create --label "alterme.install=$i" "$i-$v" >/dev/null
done

# Start the socket proxy so restore can run pg_restore and tar helpers through it.
# shellcheck disable=SC2046
docker run -d --name "$i-proxy" --restart unless-stopped $(label proxy) \
  --network none --group-add "$gid" --read-only \
  -v "$sock:/var/run/docker.sock" -v "$i-proxy:/run/alterme/proxy" \
  "$image" docker-proxy --install "$i" >/dev/null

pw_mount=""
pw_flag=""
if [ -n "${ALTERME_SNAPSHOT_PASSWORD_FILE:-}" ]; then
  pw_abs=$(cd "$(dirname "$ALTERME_SNAPSHOT_PASSWORD_FILE")" && pwd)/$(basename "$ALTERME_SNAPSHOT_PASSWORD_FILE")
  pw_mount="-v $pw_abs:/restore/password:ro"
  pw_flag="--password-file /restore/password"
fi

# Run restore with core label so EnsureNetwork connects this container to <i>.
# shellcheck disable=SC2046,SC2086
docker run --rm -i $(label core) --read-only --tmpfs /tmp \
  -v "$i-core:/data" -v "$i-proxy:/run/alterme/proxy" \
  -v "$i-backups:/backups" \
  -v "$i-nats-conf:/run/alterme/nats" -v "$i-postgres-conf:/run/alterme/postgres" \
  -v "$i-instances:/run/alterme/instances" \
  -v "$archive_abs:/restore/snapshot.tar:ro" \
  $pw_mount \
  "$image" restore --install "$i" --file /restore/snapshot.tar $pw_flag

exec "$here/dev-up.sh" "$image" "$i" "$port" "$ui_port" --reuse-proxy
