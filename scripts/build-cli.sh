#!/usr/bin/env bash
# Run in caller checkout, with a pinned Go and GoReleaser. No publishing token.
set -euo pipefail
binary=${1:?binary}; target=${2:?target}; out=${3:?output directory}
[[ "$binary" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]*$ && "$target" =~ ^\./[a-zA-Z0-9_./-]+$ ]]
[[ "$target" != *..* && "$out" = /* && ! -e "$out" ]]
version=${4:-}; source=${5:-}
if [[ -n "$version" ]]; then
  [[ "$version" =~ ^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$ && "$source" =~ ^[a-f0-9]{40}$ ]]
  [[ "$(git rev-parse HEAD)" == "$source" ]]
fi
config=$(mktemp)
trap 'rm -f "$config"' EXIT
jq -n --arg binary "$binary" --arg target "$target" --arg version "$version" --arg source "$source" '
 {version:2,project_name:$binary,
 builds:[{id:"cli",main:$target,binary:$binary,env:["CGO_ENABLED=0"],goos:["linux","darwin"],goarch:["amd64","arm64"],flags:["-trimpath"],ldflags:[]}],
 archives:[{ids:["cli"],formats:["tar.gz"],name_template:($binary+"_{{ .Os }}_{{ .Arch }}"),files:["none*"]}],
 checksum:{name_template:"checksums.txt"}}
 | if $version == "" then . else
   .builds[0] += {
     flags:["-trimpath","-buildvcs=false"],
     ldflags:[("-s -w -X main.version="+$version+" -X main.sourceRevision="+$source)],
     mod_timestamp:"{{.CommitTimestamp}}"
   } | .archives[0].builds_info = {owner:"root",group:"root"}
   end' > "$config"
# Compile the same four targets with bounded memory pressure on hosted runners.
# Name the version here. GoReleaser would read the latest Git tag and rejects the slash of product tags.
GORELEASER_CURRENT_TAG=${version:-v0.0.0} GOMAXPROCS=2 GOFLAGS=-p=2 goreleaser release --snapshot --clean --parallelism 1 --config "$config"
mkdir "$out"
for platform in linux_amd64 linux_arm64 darwin_amd64 darwin_arm64; do
  archive="$binary"_"$platform".tar.gz
  test -f "dist/$archive"
  cp "dist/$archive" "$out/"
done
(cd "$out"; sha256sum -- *.tar.gz > checksums.txt)
