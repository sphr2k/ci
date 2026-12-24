#!/usr/bin/env bash
# Run only from a reviewed signing job with the pinned Shared CI checkout.
set -euo pipefail
target=${1:?image or --file}
subject=${2:?digest or absolute path}
workflow=${3:?workflow}
revision=${4:?revision}
type=${5:-https://slsa.dev/provenance/v1}
predicate=${6:-}
[[ $GITHUB_REF_PROTECTED == true ]] || exit 1
if [[ $GITHUB_REF != refs/heads/main ]]; then
  [[ $GITHUB_EVENT_NAME == push && $GITHUB_REF == refs/tags/v* &&
     $workflow == sphr2k/ci/.github/workflows/go-cli.yml ]] || exit 1
fi
case $GITHUB_EVENT_NAME in
  push|workflow_dispatch) ;;
  schedule)
    case $workflow in
      sphr2k/ci/.github/workflows/go-cli.yml|sphr2k/ci/.github/workflows/go-oci.yml) ;;
      sphr2k/ci/.github/workflows/build-oci-packages.yml|sphr2k/ci/.github/workflows/qualify-continuous.yml) ;;
      sphr2k/ci/.github/workflows/release-finalize.yml|"$GITHUB_REPOSITORY/.github/workflows/release-installer-proof.yml") ;;
      *) exit 1 ;;
    esac ;;
  *) exit 1 ;;
esac
[[ $revision =~ ^[0-9a-f]{40}$ ]] || exit 1
if [[ $workflow != sphr2k/ci/.github/workflows/*.yml ]]; then
  [[ $workflow == "$GITHUB_REPOSITORY/.github/workflows/release-installer-proof.yml" &&
     $revision == "$GITHUB_SHA" && $target == --file && $type == https://sphr2k.github.io/ci/installer-result/v1 ]] || exit 1
fi
[[ -z $predicate || $predicate == /* ]] || exit 1
base=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
if [[ $target == --file ]]; then
  [[ $subject == /* && -f $subject && ! -L $subject ]] || exit 1
  name=${subject##*/}
  [[ $name =~ ^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$ ]] || exit 1
  [[ $GITHUB_REPOSITORY =~ ^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$ ]] || exit 1
  image="ghcr.io/$(printf %s "$GITHUB_REPOSITORY" | tr '[:upper:]' '[:lower:]')-evidence"
  # A constant layer name and timestamp keep the manifest stable across runs.
  cp -- "$subject" payload
  hash=$(sha256sum payload | cut -d' ' -f1)
  digest="sha256:$hash"
  tag="$image:file-$hash"
  oras push --artifact-type application/vnd.sphr2k.ci.file.v1 \
    --annotation org.opencontainers.image.created=1970-01-01T00:00:00Z \
    --export-manifest manifest.json "$tag" payload:application/octet-stream
  manifest="sha256:$(sha256sum manifest.json | cut -d' ' -f1)"
  [[ $(oras resolve "$tag") == "$manifest" ]] || exit 1
  ref="$image@$manifest"
  verify=(--file "$subject")
else
  name=$target
  digest=$subject
  [[ $name =~ ^ghcr[.]io/[a-z0-9_.-]+/[a-z0-9_./-]+$ && $digest =~ ^sha256:[0-9a-f]{64}$ ]] || exit 1
  ref="$name@$digest"
  [[ $(oras resolve "$ref") == "$digest" ]] || exit 1
  verify=(--oci "$ref")
fi
node "$base/sign.mjs" "$name" "$digest" "$type" bundle.json "$predicate"
media=application/vnd.dev.sigstore.bundle.v0.3+json
oras attach --artifact-type "$media" --annotation dev.sigstore.bundle.content=dsse-envelope \
  --annotation "dev.sigstore.bundle.predicateType=$type" "$ref" "bundle.json:$media"
# Read through discovery. Never authorize publication based on local signing output.
for delay in 0 3 10; do
  sleep "$delay"
  if python3 "$base/../registry_verify.py" "${verify[@]}" --repo "$GITHUB_REPOSITORY" \
      --source "$GITHUB_SHA" --ref "$GITHUB_REF" --workflow "$workflow" --revision "$revision" \
      --run "$GITHUB_RUN_ID" --attempt "$GITHUB_RUN_ATTEMPT" --predicate "$type" > verified.json; then
    jq -e --arg name "$name" --arg digest "${digest#sha256:}" --arg type "$type" '
      length > 0 and all(.[].verificationResult.statement;
        .predicateType == $type and any(.subject[]; .name == $name and .digest.sha256 == $digest))' verified.json >/dev/null
    if [[ -n $predicate ]]; then
      jq -e --slurpfile expected "$predicate" 'all(.[].verificationResult.statement; .predicate == $expected[0])' verified.json >/dev/null
    fi
    echo "Verified $type for $ref"
    exit 0
  fi
done
exit 1
