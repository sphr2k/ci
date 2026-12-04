#!/usr/bin/env bash
# ORAS builds the actual manifests/index. This script validates all readback.
# Optional fifth parameter "layout" is solely for offline contract tests.
set -euo pipefail
dir=$(realpath "${1:?archive directory}")
binary=${2:?binary}
repo=${3:?repository or layout}
candidate=${4:?candidate tag}
mode=${5:-registry}
flags=()
if [[ "$mode" == layout ]]; then
  repo=$(realpath -m "$repo")
  flags=(--oci-layout)
else
  [[ "$mode" == registry && "$repo" =~ ^ghcr[.]io/[a-z0-9_.-]+/[a-z0-9_.-]+(-cli)?$ ]]
fi
[[ "$candidate" =~ ^candidate-[a-zA-Z0-9_.-]+$ ]]
python3 "$(dirname "$0")/cli-archives.py" "$dir" "$binary" >&2
cd "$dir"
digests=()
for platform in linux_amd64 linux_arm64 darwin_amd64 darwin_arm64; do
  name="$binary"_"$platform".tar.gz
  os=${platform%_*}; arch=${platform#*_}
  tag="$candidate-$platform"
  oras push "${flags[@]}" --artifact-platform "$os/$arch" --artifact-type application/vnd.mise.tool.v1 "$repo:$tag" "$name:application/gzip" >&2
  descriptor=$(oras manifest fetch "${flags[@]}" --descriptor "$repo:$tag")
  digest=$(jq -er '.digest | select(test("^sha256:[0-9a-f]{64}$"))' <<< "$descriptor")
  manifest=$(oras manifest fetch "${flags[@]}" "$repo@$digest")
  sum=$(sha256sum "$name" | cut -d' ' -f1)
  size=$(wc -c < "$name" | tr -d ' ')
  jq -e --arg digest "sha256:$sum" --arg name "$name" --argjson size "$size" '
    .schemaVersion==2 and .mediaType=="application/vnd.oci.image.manifest.v1+json" and
    .artifactType=="application/vnd.mise.tool.v1" and (.layers|length)==1 and
    .layers[0].mediaType=="application/gzip" and .layers[0].digest==$digest and
    .layers[0].size==$size and .layers[0].annotations["org.opencontainers.image.title"]==$name
  ' <<< "$manifest" >/dev/null
  digests+=("$digest")
done
oras manifest index create "${flags[@]}" "$repo:$candidate" "${digests[@]}" >&2
descriptor=$(oras manifest fetch "${flags[@]}" --descriptor "$repo:$candidate")
root=$(jq -er '.digest | select(test("^sha256:[0-9a-f]{64}$"))' <<< "$descriptor")
index=$(oras manifest fetch "${flags[@]}" "$repo@$root")
expected=$(printf '%s\n' "${digests[@]}" | jq -R . | jq -s .)
jq -e --argjson expected "$expected" '
  .schemaVersion==2 and .mediaType=="application/vnd.oci.image.index.v1+json" and
  (.manifests|length)==4 and
  ([.manifests[].digest]|sort)==($expected|sort) and
  ([.manifests[]|.platform.os+"/"+.platform.architecture]|sort)==["darwin/amd64","darwin/arm64","linux/amd64","linux/arm64"] and
  all(.manifests[]; .mediaType=="application/vnd.oci.image.manifest.v1+json" and .size>0 and .size<=1048576 and
    ((.platform.variant // "")=="" or (.platform.architecture=="arm64" and .platform.variant=="v8")) and
    (.platform["os.version"]==null and .platform["os.features"]==null))
' <<< "$index" >/dev/null
# Return only machine-readable output, no tool logs.
jq -cn --arg digest "$root" --argjson index "$index" '{digest:$digest,matrix:{include:[$index.manifests[]|{digest,os:.platform.os,arch:.platform.architecture}]}}'

