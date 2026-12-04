#!/usr/bin/env bash
# Only invoked from a verified protected-tag release job. No rebuild or clobber.
set -euo pipefail
image=${1:?image}; root=${2:?root}; dir=$(realpath "${3:?archives}"); binary=${4:?binary}
tag=${GITHUB_REF#refs/tags/}
[[ "$GITHUB_REF" == "refs/tags/$tag" && "$tag" =~ ^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$ ]]
status=$(gh api "repos/$GITHUB_REPOSITORY/compare/$GITHUB_SHA...main" --jq .status)
[[ "$status" == identical || "$status" == ahead ]]
python3 "$(dirname "$0")/cli-archives.py" "$dir" "$binary"
# Verify every release archive is exactly the layer of the already verified index.
index=$(oras manifest fetch "$image@$root")
while IFS=$'\t' read -r child platform; do
  name="$binary"_"$platform".tar.gz
  expected="sha256:$(sha256sum "$dir/$name" | cut -d' ' -f1)"
  oras manifest fetch "$image@$child" | jq -e --arg sha "$expected" --arg name "$name" '.artifactType=="application/vnd.mise.tool.v1" and (.layers|length)==1 and .layers[0].digest==$sha and .layers[0].annotations["org.opencontainers.image.title"]==$name' >/dev/null
done < <(jq -r '.manifests[]|[.digest,(.platform.os+"_"+.platform.architecture)]|@tsv' <<< "$index")
tags=$(oras repo tags "$image")
if grep -Fxq "$tag" <<< "$tags"; then
  [[ "$(oras resolve "$image:$tag")" == "$root" ]] || { echo "Immutable version conflict" >&2; exit 1; }
fi
releases=$(gh api --paginate "repos/$GITHUB_REPOSITORY/releases?per_page=100" --jq '.[]|[.tag_name,.draft]|@tsv')
existing=$(awk -F '\t' -v tag="$tag" '$1==tag{print $2}' <<< "$releases")
if [[ -z "$existing" ]]; then
  gh release create "$tag" "$dir"/*.tar.gz "$dir/checksums.txt" --repo "$GITHUB_REPOSITORY" --verify-tag --draft --latest=false --title "$tag" --notes "Verified native CLI archives and OCI index: $image@$root"
  existing=true
fi
[[ "$existing" == true || "$existing" == false ]]
# Recover incomplete drafts only by uploading missing exact assets. Never clobber.
assets=$(gh release view "$tag" --repo "$GITHUB_REPOSITORY" --json assets --jq '.assets[].name')
for asset in "$dir"/*.tar.gz "$dir/checksums.txt"; do
  if ! grep -Fxq "$(basename "$asset")" <<< "$assets"; then
    [[ "$existing" == true ]]
    gh release upload "$tag" "$asset" --repo "$GITHUB_REPOSITORY"
  fi
done
readback=$(mktemp -d)
trap 'rm -rf "$readback"' EXIT
gh release download "$tag" --repo "$GITHUB_REPOSITORY" --pattern '*.tar.gz' --pattern checksums.txt --dir "$readback"
python3 "$(dirname "$0")/cli-archives.py" "$readback" "$binary"
cmp "$dir/checksums.txt" "$readback/checksums.txt"
for asset in "$dir"/*.tar.gz; do cmp "$asset" "$readback/$(basename "$asset")"; done
# Registry and GitHub release are separate systems, never an atomic transaction.
if ! grep -Fxq "$tag" <<< "$tags"; then oras tag "$image@$root" "$tag"; fi
[[ "$(oras resolve "$image:$tag")" == "$root" ]]
if [[ "$existing" == true ]]; then gh release edit "$tag" --repo "$GITHUB_REPOSITORY" --draft=false --latest=false; fi
[[ "$(gh release view "$tag" --repo "$GITHUB_REPOSITORY" --json isDraft --jq .isDraft)" == false ]]

