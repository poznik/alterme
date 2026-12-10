#!/bin/sh
# Remove an installation started by dev-up.sh: its containers and network, and
# with --volumes its data too.
# Usage: tools/dev-down.sh [install-name] [--volumes]
set -eu

i=${1:-alterme}
filter="label=alterme.install=$i"

ids=$(docker ps -aq --filter "$filter")
[ -z "$ids" ] || docker rm -f $ids >/dev/null
docker network rm "$i" "$i-internet" >/dev/null 2>&1 || true
if [ "${2:-}" = --volumes ]; then
  vols=$(docker volume ls -q --filter "$filter")
  [ -z "$vols" ] || docker volume rm $vols >/dev/null
fi
echo "$i: removed"
