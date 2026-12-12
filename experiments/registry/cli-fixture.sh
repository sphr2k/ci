#!/usr/bin/env bash
set -euo pipefail
repo=ghcr.io/sphr2k/ci-registry-probe
version=1.$GITHUB_RUN_ID.$GITHUB_RUN_ATTEMPT
tags=()
for platform in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64; do
  tag="fixture-$version-${platform//\//-}"
  tags+=("$tag")
  printf 'fixture %s\n' "$platform" > example
  tar czf example.tar.gz example
  oras push --artifact-type application/vnd.mise.tool.v1 --artifact-platform "$platform" \
    "$repo:$tag" example.tar.gz:application/gzip
done
oras manifest index create "$repo:v$version" "${tags[@]}"
digest=$(oras resolve "$repo:v$version")
oras manifest fetch "$repo@$digest" > index.json
echo "${digest#sha256:}  index.json" | sha256sum -c
node sign.mjs index.json
type=application/vnd.dev.sigstore.bundle.v0.3+json
oras attach --artifact-type "$type" "$repo@$digest" "index.json.bundle.json:$type"
echo "fixture $version $digest"
