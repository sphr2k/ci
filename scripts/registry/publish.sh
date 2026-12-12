#!/usr/bin/env bash
# Run only from a reviewed signing job with the pinned Shared CI checkout.
set -euo pipefail
image=${1:?image}
digest=${2:?digest}
workflow=${3:?workflow}
revision=${4:?revision}
type=${5:-https://slsa.dev/provenance/v1}
predicate=${6:-}
[[ $GITHUB_REF == refs/heads/main && $GITHUB_REF_PROTECTED == true ]]
[[ $GITHUB_EVENT_NAME == push || $GITHUB_EVENT_NAME == workflow_dispatch ]]
[[ $image =~ ^ghcr[.]io/[a-z0-9_.-]+/[a-z0-9_./-]+$ && $digest =~ ^sha256:[0-9a-f]{64}$ ]]
[[ $revision =~ ^[0-9a-f]{40}$ && $workflow == sphr2k/ci/.github/workflows/*.yml ]]
[[ -z $predicate || $predicate == /* ]]
base=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
ref="$image@$digest"
[[ $(oras resolve "$ref") == "$digest" ]]
node "$base/sign.mjs" "$image" "$digest" "$type" bundle.json "$predicate"
media=application/vnd.dev.sigstore.bundle.v0.3+json
oras attach --artifact-type "$media" --annotation dev.sigstore.bundle.content=dsse-envelope \
  --annotation "dev.sigstore.bundle.predicateType=$type" "$ref" "bundle.json:$media"
# Read through discovery. Never authorize publication based on local signing output.
for delay in 0 3 10; do
  sleep "$delay"
  if python3 "$base/../registry_verify.py" --oci "$ref" --repo "$GITHUB_REPOSITORY" \
      --source "$GITHUB_SHA" --ref "$GITHUB_REF" --workflow "$workflow" --revision "$revision" \
      --run "$GITHUB_RUN_ID" --attempt "$GITHUB_RUN_ATTEMPT" --predicate "$type" > verified.json; then
    jq -e --arg image "$image" --arg digest "${digest#sha256:}" --arg type "$type" '
      length > 0 and all(.[].verificationResult.statement;
        .predicateType == $type and any(.subject[]; .name == $image and .digest.sha256 == $digest))' verified.json >/dev/null
    if [[ -n $predicate ]]; then
      jq -e --slurpfile expected "$predicate" 'all(.[].verificationResult.statement; .predicate == $expected[0])' verified.json >/dev/null
    fi
    echo "Verified $type for $ref"
    exit 0
  fi
done
exit 1
