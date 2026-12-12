#!/bin/sh
# Usage: sh tools/acceptance/build-catalog.sh <registry-host:port> <index.json> [--with-probes]
# The caller starts the local registry before building the catalog.
set -eu

registry=${1:?registry host:port}
out=${2:?catalog output path}
with_probes=${3:-}
case "$with_probes" in
""|--with-probes|--stage1) ;;
*) echo "unknown option: $with_probes" >&2; exit 2 ;;
esac
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
ctx=$(mktemp -d)
trap 'rm -rf "$ctx"' EXIT

mkdir -p "$ctx/sdk/python" "$ctx/modules"
cp -R "$root/contracts" "$ctx/contracts"
cp -R "$root/sdk/python/src" "$root/sdk/python/pyproject.toml" "$root/sdk/python/README.md" "$ctx/sdk/python/"
for id in demo raw collector-imap ai-router llm-deepseek channel-telegram assistant; do
  cp -R "$root/modules/$id" "$ctx/modules/"
done
printf '%s\n' '**/__pycache__' '**/.venv' '**/*.py[cod]' > "$ctx/.dockerignore"

build_entry() {
  module_dir=$1
  image=$2
  version=$3
  manifest=$4
  docker build -f "$ctx/$module_dir/Dockerfile" \
    --build-arg "MANIFEST=$manifest" --build-arg "REGISTRY=$registry" \
    -t "$registry/$image:$version" "$ctx" >&2
  docker push "$registry/$image:$version" >&2
  image_refs=$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$registry/$image:$version")
  image_ref=$(printf '%s\n' "$image_refs" | awk -v prefix="$registry/$image@" 'index($0, prefix) == 1 {print; exit}')
  # catalog.py sets image to this reference. The Dockerfile sets the same repository without the digest.
  printf '%s=%s\n' "$ctx/$module_dir/$manifest" "${image_ref:?missing registry digest for $image:$version}"
}

if [ "$with_probes" = --stage1 ]; then
  # Only the disposable build context sees the offline endpoints and public test CA.
  cp "${STAGE1_CA:?}" "$ctx/test-ca.pem"
  for module in collector-imap channel-telegram llm-deepseek; do
    printf '\nCOPY test-ca.pem /test-ca.pem\nENV SSL_CERT_FILE=/test-ca.pem\n' >> "$ctx/modules/$module/Dockerfile"
  done
  python3 - "$ctx/modules" "${STAGE1_API:?}" <<'PY'
import ipaddress, pathlib, sys
root, address = sys.argv[1:]
host, port = address.split(":")
assert ipaddress.ip_address(host).is_private and 0 < int(port) < 65536
for source, domain in (("channel-telegram/channel.py", "api.telegram.org"),
                       ("llm-deepseek/connector.py", "api.deepseek.com")):
    path = pathlib.Path(root) / source
    data = path.read_text()
    assert data.count(domain) == 1
    path.write_text(data.replace(domain, address))
PY
else
  demo_10=$(build_entry modules/demo alterme-demo 1.0.0 alterme.yaml)
  demo_11=$(build_entry modules/demo alterme-demo 1.1.0 alterme-1.1.0.yaml)
  demo_20=$(build_entry modules/demo alterme-demo 2.0.0 alterme-2.0.0.yaml)
fi
raw=$(build_entry modules/raw alterme-raw 1.0.0 alterme.yaml)
imap=$(build_entry modules/collector-imap alterme-collector-imap 1.0.0 alterme.yaml)
router=$(build_entry modules/ai-router alterme-ai-router 1.0.0 alterme.yaml)
deepseek=$(build_entry modules/llm-deepseek alterme-llm-deepseek 1.0.0 alterme.yaml)
channel=$(build_entry modules/channel-telegram alterme-channel-telegram 1.0.0 alterme.yaml)
assistant=$(build_entry modules/assistant alterme-assistant 1.0.0 alterme.yaml)
set -- --entry "$raw" --entry "$imap" \
  --entry "$router" --entry "$deepseek" --entry "$channel" --entry "$assistant"
if [ "$with_probes" != --stage1 ]; then
  set -- --entry "$demo_10" --entry "$demo_11" --entry "$demo_20" "$@"
fi
if [ "$with_probes" = --with-probes ]; then
  mkdir -p "$ctx/tools/acceptance/probe"
  cp -R "$here/probe/." "$ctx/tools/acceptance/probe/"
  cp -R "$here/llm-fake" "$ctx/tools/acceptance/"
  fake=$(build_entry tools/acceptance/llm-fake alterme-llm-fake 1.0.0 alterme.yaml)
  probe=$(build_entry tools/acceptance/probe alterme-probe 1.0.0 manifest-probe.yaml)
  probe_net=$(build_entry tools/acceptance/probe alterme-probe-net 1.0.0 manifest-probe-net.yaml)
  set -- "$@" --entry "$probe" --entry "$probe_net" --entry "$fake"
fi

uv --project "$root/sdk/python" run python "$here/../catalog.py" --out "$out" "$@"
