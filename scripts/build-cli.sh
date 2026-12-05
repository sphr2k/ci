#!/usr/bin/env bash
# Run in caller checkout, with a pinned Go and GoReleaser. No publishing token.
set -euo pipefail
binary=${1:?binary}; target=${2:?target}; out=${3:?output directory}
[[ "$binary" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]*$ && "$target" =~ ^\./[a-zA-Z0-9_./-]+$ ]]
[[ "$target" != *..* && "$out" = /* && ! -e "$out" ]]
config=$(mktemp)
trap 'rm -f "$config"' EXIT
jq -n --arg binary "$binary" --arg target "$target" '
 {version:2,project_name:$binary,
 builds:[{
   id:"cli",
   main:$target,
   binary:$binary,
   env:["CGO_ENABLED=0"],
   goos:["linux","darwin"],
   goarch:["amd64","arm64"],
   flags:["-trimpath"],
   ldflags:["-s -w -X main.version={{.Version}} -X main.commit={{.Commit}} -X main.date={{.CommitDate}}"],
   mod_timestamp:"{{.CommitTimestamp}}"
 }],
 archives:[{
   ids:["cli"],
   formats:["tar.gz"],
   name_template:($binary+"_{{ .Os }}_{{ .Arch }}"),
   files:["none*"],
   builds_info:{owner:"root",group:"root"}
 }],
 checksum:{name_template:"checksums.txt"}}' > "$config"
goreleaser release --snapshot --clean --config "$config"
mkdir "$out"
for platform in linux_amd64 linux_arm64 darwin_amd64 darwin_arm64; do
  archive="$binary"_"$platform".tar.gz
  test -f "dist/$archive"
  cp "dist/$archive" "$out/"
done
(cd "$out"; sha256sum -- *.tar.gz > checksums.txt)
