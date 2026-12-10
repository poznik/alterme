#!/bin/sh
# Pin the system component images: look up the digest of the multi-architecture
# index of each Name:Tag in core/internal/system/images.go and write it there.
# Usage: tools/pin-images.sh   (then review the diff and run the tests)
set -eu

file=core/internal/system/images.go
names=$(sed -n 's/^[[:space:]]*Name:[[:space:]]*"\([^"]*\)",$/\1/p' "$file")
for name in $names; do
  tag=$(awk -v n="$name" '$0 ~ "Name: *\"" n "\"" {f=1} f && /Tag:/ {gsub(/.*Tag: *"|",?$/, ""); print; exit}' "$file")
  digest=$(docker buildx imagetools inspect "$name:$tag" --format '{{json .Manifest.Digest}}' | tr -d '"')
  case $digest in sha256:*) ;; *) echo "no digest for $name:$tag" >&2; exit 1 ;; esac
  # Replace the Digest line that follows this image's Name line.
  awk -v n="$name" -v d="$digest" '
    $0 ~ "Name: *\"" n "\"" {f=1}
    f && /Digest:/ {sub(/"sha256:[0-9a-f]*"/, "\"" d "\""); f=0}
    {print}' "$file" >"$file.tmp" && mv "$file.tmp" "$file"
  echo "$name:$tag -> $digest"
done
