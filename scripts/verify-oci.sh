#!/usr/bin/env bash
# Independent readback, no OIDC permission. Never executes caller code.
set -euo pipefail
kind=${1:?kind}; image=${2:?image}; root=${3:?root}; workflow=${4:?workflow}; revision=${5:?revision}
[[ "$revision" =~ ^[0-9a-f]{40}$ && "$workflow" == sphr2k/ci/.github/workflows/*@* ]]
base=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
oras manifest fetch "$image@$root" > index.json
# Inventory validation also rejects missing, duplicate or wrong platforms.
python3 "$base/evidence.py" inventory "$kind" "$image" "$root" index.json >/dev/null
verify_subject() {
  local subject="$1" platform="$2" uri
  cosign verify --certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-identity "https://github.com/$workflow" "$image@$subject" >/dev/null
  local predicates=(https://slsa.dev/provenance/v1 https://spdx.dev/Document/v2.3 https://in-toto.io/attestation/test-result/v0.1)
  if [[ "$platform" != index ]]; then predicates+=(https://sphr2k.github.io/ci/vulnerability-result/v1); fi
  local sbom_hash=
  for uri in "${predicates[@]}"; do
    gh attestation verify "oci://$image@$subject" --repo "$GITHUB_REPOSITORY" --source-digest "$GITHUB_SHA" --source-ref "$GITHUB_REF" --signer-workflow "${workflow%@*}" --signer-digest "$revision" --deny-self-hosted-runners --bundle-from-oci --predicate-type "$uri" --format json > verified.json
    python3 "$base/evidence.py" verify "$kind" "$platform" "$GITHUB_REPOSITORY" "$GITHUB_SHA" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" "$workflow" "$image" "$subject" "$uri" verified.json --index index.json
    if [[ "$uri" == https://spdx.dev/Document/v2.3 && "$platform" != index ]]; then
      sbom_hash=$(python3 -c 'import json,hashlib; a=json.load(open("verified.json")); hs={hashlib.sha256(json.dumps(x["verificationResult"]["statement"]["predicate"],sort_keys=True,separators=(",",":")).encode()).hexdigest() for x in a}; assert len(hs)==1; print(hs.pop())')
    elif [[ "$uri" == https://sphr2k.github.io/ci/vulnerability-result/v1 ]]; then
      jq -e --arg hash "$sbom_hash" 'length>0 and all(.[]; .verificationResult.statement.predicate.sbomSha256==$hash)' verified.json >/dev/null
    fi
  done
  if [[ "$kind" == cli && "$platform" != index ]]; then
    oras manifest fetch "$image@$subject" > child.json
    local blob archive
    read -r archive blob < <(jq -er 'select(.artifactType=="application/vnd.mise.tool.v1" and (.layers|length)==1)|.layers[0]|select(.mediaType=="application/gzip" and (.annotations["org.opencontainers.image.title"]|test("^[A-Za-z0-9_][A-Za-z0-9_.-]*[.]tar[.]gz$")))|[.annotations["org.opencontainers.image.title"],.digest]|@tsv' child.json)
    oras blob fetch --output "$archive" "$image@$blob"
    [[ "$(sha256sum "$archive" | cut -d' ' -f1)" == "${blob#sha256:}" ]]
    gh attestation verify "$archive" --repo "$GITHUB_REPOSITORY" --source-digest "$GITHUB_SHA" --source-ref "$GITHUB_REF" --signer-workflow "${workflow%@*}" --signer-digest "$revision" --deny-self-hosted-runners >/dev/null
  fi
}
verify_subject "$root" index
while IFS=$'\t' read -r digest platform; do
  verify_subject "$digest" "$platform"
done < <(jq -r '.manifests[]|[.digest,(.platform.os+"/"+.platform.architecture)]|@tsv' index.json)

