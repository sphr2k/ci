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
repo=ghcr.io/sphr2k/incus-ops-cli
digest=sha256:e575dbf0d27750ece07f3f93454b3ca0e03cb0c21157411a46b9b1227a68ce7a
subject=https://github.com/sphr2k/ci/.github/workflows/go-cli.yml@b8e126d2f0b9b29626af87eef5e22c8c745a9f13
cat > mise.toml <<CONFIG
[tools]
oras = "1.3.4"
gh = "2.106.1"
"oci:incus-ops" = {version="0.45.0", repository="$repo", tag_prefix="v", digest="$digest", source="sphr2k/incus-ops", issuer="https://token.actions.githubusercontent.com", subject="$subject"}
"oci:pinned" = {version="0.45.0", binary="incus-ops", repository="$repo", tag_prefix="v", verification="digest", digest="$digest"}
CONFIG
mise trust
mise plugins link oci "$plugin"
mise install
binary=$(mise which incus-ops)
test -x "$binary"
cmp "$binary" "$MISE_DATA_DIR/installs/oci-pinned/0.45.0/bin/incus-ops"
cat >> mise.toml <<CONFIG
"oci:wrong" = {version="0.45.0", binary="incus-ops", repository="$repo", tag_prefix="v", digest="$digest", source="sphr2k/incus-ops", issuer="https://token.actions.githubusercontent.com", subject="${subject/go-cli/incorrect}"}
CONFIG
if mise install oci:wrong@0.45.0 >wrong.log 2>&1; then exit 1; fi
grep -F 'no verified SLSA provenance' wrong.log
