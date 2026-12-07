#!/usr/bin/env bash
set -euo pipefail

# The caller supplies an absolute output directory and repository-relative Go target.
directory=$1
target=$2
provider=$3
version=$4
output=$5

[[ "$directory" =~ ^[a-zA-Z0-9_./-]+$ && "$directory" != /* && "$directory" != *..* ]]
[[ "$target" =~ ^[a-zA-Z0-9_./-]+$ && "$target" != /* && "$target" != *..* ]]
[[ "$provider" =~ ^[a-z0-9][a-z0-9_-]*$ ]]
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?$ ]]
[[ "$output" = /* && ! -e "$output" ]]

mkdir -p "$output/packages"
cd "$directory"
platforms=(darwin_arm64 linux_amd64 linux_arm64)
for platform in "${platforms[@]}"; do
  binary="terraform-provider-${provider}_v${version}"
  archive="$output/packages/terraform-provider-${provider}_${version}_${platform}.zip"
  GOOS="${platform%_*}" GOARCH="${platform#*_}" CGO_ENABLED=0 GOTOOLCHAIN=local \
    go build -trimpath -o "$output/packages/$binary" "$target"
  TZ=UTC touch -t 198001010000 "$output/packages/$binary"
  TZ=UTC zip -q -X -j "$archive" "$output/packages/$binary"
  (
    cd "$output/packages"
    oras push --oci-layout "$output/layout:$platform" \
      --artifact-type application/vnd.opentofu.provider-target \
      --artifact-platform "${platform/_//}" "${archive##*/}:archive/zip"
  )
done

oras manifest index create --oci-layout "$output/layout:$version" \
  --artifact-type application/vnd.opentofu.provider "${platforms[@]}"
