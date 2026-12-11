#!/bin/sh
# Start an installation for development: the Docker socket proxy and the core.
# The core then brings up NATS and Postgres itself. install.sh will do the same.
# Run again to replace the proxy and the core with another image; data stays.
# Usage: tools/dev-up.sh <image> [install-name] [port] [ui-port]
# Extra flags of the core go in ALTERME_CORE_FLAGS, e.g. "--hostnames 192.0.2.10".
set -eu

image=${1:?image}
i=${2:-alterme}
port=${3:-8443}
ui_port=${4:-$((port + 1))}
sock=${DOCKER_SOCKET:-/var/run/docker.sock}
gid=$(stat -c %g "$sock")

label() { echo "--label alterme.install=$i --label alterme.role=$1"; }

# Restore already created the proxy and volumes. Never remove a container
# that appeared under the target name while the archive was being restored.
if [ "${5:-}" != --reuse-proxy ]; then
  docker rm -f "$i-core" "$i-proxy" >/dev/null 2>&1 || true
  for v in core proxy nats-conf postgres-conf instances backups; do
    docker volume create --label "alterme.install=$i" "$i-$v" >/dev/null
  done

  # The proxy has no network at all and runs as nonroot with the socket's group.
  # shellcheck disable=SC2046
  docker run -d --name "$i-proxy" --restart unless-stopped $(label proxy) \
    --network none --group-add "$gid" --read-only \
    -v "$sock:/var/run/docker.sock" -v "$i-proxy:/run/alterme/proxy" \
    "$image" docker-proxy --install "$i" >/dev/null
fi

# The core connects itself to the installation network once it exists.
# shellcheck disable=SC2046,SC2086
docker run -d --name "$i-core" --restart unless-stopped $(label core) \
  -p "$port:8443" -p "$ui_port:8444" --read-only --tmpfs /tmp \
  -v "$i-core:/data" -v "$i-proxy:/run/alterme/proxy" \
  -v "$i-backups:/backups" \
  -v "$i-nats-conf:/run/alterme/nats" -v "$i-postgres-conf:/run/alterme/postgres" \
  -v "$i-instances:/run/alterme/instances" \
  "$image" serve --install "$i" --core-public-port "$port" --ui-listen :8444 --ui-public-port "$ui_port" ${ALTERME_CORE_FLAGS:-} >/dev/null

echo "$i: core on https://localhost:$port (ui proxy on :$ui_port)"
