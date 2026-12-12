#!/usr/bin/env bash
set -euo pipefail
repo=ghcr.io/sphr2k/ci-registry-probe
files=(cli.tar.gz source.json qualification.json)
printf '{"commit":"%s"}\n' "$GITHUB_SHA" > source.json
printf '{"run":"%s","attempt":"%s"}\n' "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" > qualification.json
tar czf cli.tar.gz source.json
node sign.mjs "${files[@]}"
mkdir readback
for file in "${files[@]}"; do
  tag="$repo:fixture-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT-$file"
  oras push "$tag" "$file"
  subject="$repo@$(oras resolve "$tag")"
  type=application/vnd.dev.sigstore.bundle.v0.3+json
  oras attach --artifact-type "$type" "$subject" "$file.bundle.json:$type"
  digest=$(oras discover --format json "$subject" |
    jq -er --arg t "$type" '[.referrers[] | select(.artifactType==$t)] | if length==1 then .[0].digest else error("ambiguous evidence") end')
  echo "$file $subject $digest"
  oras pull "$subject" -o readback
  oras pull "$repo@$digest" -o readback
  cmp "$file" "readback/$file"
  cmp "$file.bundle.json" "readback/$file.bundle.json"
done
cd readback
export GH_CONFIG_DIR="$RUNNER_TEMP/empty-gh"
unset GH_TOKEN GITHUB_TOKEN
policy=(--repo "$GITHUB_REPOSITORY" --source-ref "$GITHUB_REF" --source-digest "$GITHUB_SHA"
  --signer-digest "$GITHUB_SHA" --signer-workflow "$GITHUB_REPOSITORY/.github/workflows/registry-probe.yml"
  --deny-self-hosted-runners)
verify() {
  gh attestation verify "$1" --bundle "$2" "${policy[@]}" --format json > verified.json
}
for file in "${files[@]}"; do
  verify "$file" "$file.bundle.json"
  jq -e --arg run "$GITHUB_SERVER_URL/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID/attempts/$GITHUB_RUN_ATTEMPT" \
    '.[0].verificationResult.statement.predicate.runDetails.metadata.invocationId == $run' verified.json
done
jq 'del(.verificationMaterial.timestampVerificationData)' source.json.bundle.json > missing.bundle.json
if verify source.json missing.bundle; then exit 1; fi
if verify source.json qualification.json.bundle; then exit 1; fi
policy+=(--cert-oidc-issuer https://invalid.example)
if verify source.json source.json.bundle; then exit 1; fi
