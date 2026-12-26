#!/usr/bin/env bash
# Download the cictl of this commit. It is used only if cictl.yml has built it on main from this commit. In any other
# case the action builds it, so nothing here fails the job.
set -euo pipefail

skip() {
  echo "cictl is built here: $1"
  exit 0
}

revision=$(git -C "$GITHUB_ACTION_PATH" rev-parse HEAD) || skip "the commit of sphr2k/ci is unknown"
case $(uname -s)-$(uname -m) in
  Linux-x86_64) platform=linux-amd64 ;;
  Linux-aarch64) platform=linux-arm64 ;;
  *) skip "there is none for this platform" ;;
esac
directory=$RUNNER_TEMP/cictl
mkdir -p "$directory"

registry=https://ghcr.io/v2/sphr2k/ci/cictl
get() {
  curl --fail --silent --show-error --location --retry 2 --max-time 60 --header "Authorization: Bearer $token" "$@"
}
token=$(curl --fail --silent --show-error --retry 2 --max-time 20 'https://ghcr.io/token?scope=repository:sphr2k/ci/cictl:pull' | jq -er .token) ||
  skip "GHCR gives no access"
manifest=$(get --header 'Accept: application/vnd.oci.image.manifest.v1+json' "$registry/manifests/$revision-$platform") ||
  skip "$revision is not published"
for file in "cictl-$platform" "cictl-$platform.json"; do
  digest=$(jq -er --arg name "$file" '.layers[] | select(.annotations["org.opencontainers.image.title"] == $name) | .digest' <<< "$manifest") ||
    skip "$file is missing"
  get --output "$directory/$file" "$registry/blobs/$digest" || skip "$file cannot be read"
done
# The signature covers the bytes, so the registry is not trusted.
gh attestation verify "$directory/cictl-$platform" --bundle "$directory/cictl-$platform.json" --repo sphr2k/ci \
  --signer-workflow sphr2k/ci/.github/workflows/cictl.yml --signer-digest "$revision" \
  --source-ref refs/heads/main --source-digest "$revision" --deny-self-hosted-runners > /dev/null || skip "its signature is not valid"
mv "$directory/cictl-$platform" "$directory/cictl"
chmod 0755 "$directory/cictl"
echo "cictl of $revision"
echo found=true >> "$GITHUB_OUTPUT"
