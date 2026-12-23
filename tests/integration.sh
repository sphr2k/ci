#!/usr/bin/env bash
# Install an existing attested, immutable release. Never execute the downloaded tool.
set -euo pipefail
plugin=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
unset GH_TOKEN GITHUB_TOKEN MISE_ENV
export MISE_DATA_DIR="$work/data" MISE_CONFIG_DIR="$work/config" MISE_CACHE_DIR="$work/cache" MISE_STATE_DIR="$work/state"
export DOCKER_CONFIG="$work/docker" GH_CONFIG_DIR="$work/gh" MISE_YES=1
mkdir "$DOCKER_CONFIG"
repo=ghcr.io/sphr2k/platform-cli
digest=sha256:a84787479d83c83b62b0fa02a87c0b386e39ea967d4a4a1435e9688673ab3f5b
subject=https://github.com/sphr2k/ci/.github/workflows/go-cli.yml@f1b785bfd471eb9a50c2fcfb7b44f68e6e8f3a31
cat > mise.toml <<CONFIG
[tools]
oras = "1.3.4"
gh = "2.106.1"
# GitHub TSA fixture from sphr2k/ci/actions/runs/49006457103.
"oci:example" = {version="1.0.0-probe.49006457103.1", repository="ghcr.io/sphr2k/ci-registry-probe", tag_prefix="v", digest="sha256:0fc1dab3dbd76d8e56c2ffb7c76acb63190d8bcc6848077c9447f9c09bcfe62a", source="sphr2k/ci", issuer="https://token.actions.githubusercontent.com", subject="https://github.com/sphr2k/ci/.github/workflows/cli-fixture.yml@b35e893cff195c716a3818b263af1baca2fe905b"}
"oci:platformctl" = {version="0.1.0", repository="$repo", tag_prefix="v", digest="$digest", source="sphr2k/platform", issuer="https://token.actions.githubusercontent.com", subject="$subject"}
"oci:pinned" = {version="0.1.0", binary="platformctl", repository="$repo", tag_prefix="v", verification="digest", digest="$digest"}
CONFIG
mise trust
mise plugins link oci "$plugin"
mise install
os=$(uname -s | tr '[:upper:]' '[:lower:]')
case $(uname -m) in
  x86_64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) exit 1 ;;
esac
printf 'fixture %s/%s\n' "$os" "$arch" | cmp - "$(mise which example)"
binary=$(mise which platformctl)
test -x "$binary"
cmp "$binary" "$MISE_DATA_DIR/installs/oci-pinned/0.1.0/bin/platformctl"
cat >> mise.toml <<CONFIG
"oci:wrong" = {version="0.1.0", binary="platformctl", repository="$repo", tag_prefix="v", digest="$digest", source="sphr2k/platform", issuer="https://token.actions.githubusercontent.com", subject="${subject/go-cli/incorrect}"}
CONFIG
if mise install oci:wrong@0.1.0 >wrong.log 2>&1; then exit 1; fi
grep -F 'no verified SLSA provenance' wrong.log
