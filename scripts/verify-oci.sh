#!/usr/bin/env bash
# Independent readback, no OIDC permission. Never executes caller code.
set -euo pipefail
kind=${1:?kind}; image=${2:?image}; root=${3:?root}; workflow=${4:?workflow}; revision=${5:?revision}
mode=${6:-all}
[[ "$mode" == all || "$mode" == platform-tests ]]
[[ "$revision" =~ ^[0-9a-f]{40}$ && "$workflow" == sphr2k/ci/.github/workflows/*@* ]]
base=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
oras manifest fetch "$image@$root" > index.json
# Inventory validation also rejects missing, duplicate or wrong platforms.
python3 "$base/evidence.py" inventory "$kind" "$image" "$root" index.json >/dev/null
# The finalizer verifies CLI and runtime concurrently. GitHub CLI refreshes
# its TUF cache here even if it is warm, so each verification owns its cache.
XDG_CACHE_HOME="$work/gh-cache" gh attestation trusted-root > trusted_root.jsonl
verify_subject() (
  local subject="$1" platform="$2" uri
  cd "$(mktemp -d "$work/subject.XXXXXXXX")"
  # Cosign writes TUF metadata. Concurrent subjects must not share that store.
  export TUF_ROOT="$PWD/tuf"
  if [[ "$mode" == all ]]; then
    cosign verify --certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-identity "https://github.com/$workflow" "$image@$subject" >/dev/null
  fi
  if [[ "$platform" == index ]]; then
    cp "$work/index.json" manifest.json
  else
    oras manifest fetch "$image@$subject" > manifest.json
  fi
  # GitHub CLI hashes the raw manifest as the attestation subject.
  [[ "$(sha256sum manifest.json | cut -d' ' -f1)" == "${subject#sha256:}" ]]
  python3 "$base/oci_bundles.py" "$image" "$subject" > bundles.jsonl
  local predicates=(https://slsa.dev/provenance/v1 https://spdx.dev/Document/v2.3 https://in-toto.io/attestation/test-result/v0.1)
  if [[ "$platform" != index ]]; then predicates+=(https://sphr2k.github.io/ci/vulnerability-result/v1); fi
  if [[ "$mode" == platform-tests ]]; then predicates=(https://in-toto.io/attestation/test-result/v0.1); fi
  local sbom_hash=
  for uri in "${predicates[@]}"; do
    gh attestation verify manifest.json --bundle bundles.jsonl --custom-trusted-root "$work/trusted_root.jsonl" --repo "$GITHUB_REPOSITORY" --source-digest "$GITHUB_SHA" --source-ref "$GITHUB_REF" --signer-workflow "${workflow%@*}" --signer-digest "$revision" --deny-self-hosted-runners --predicate-type "$uri" --format json > verified.json
    python3 "$base/evidence.py" verify "$kind" "$platform" "$GITHUB_REPOSITORY" "$GITHUB_SHA" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" "$workflow" "$image" "$subject" "$uri" verified.json --index "$work/index.json" --cli-qualification "${CLI_QUALIFICATION:-native}" > accepted.json
    printf 'Verified predicate policy %s %s\n' "$uri" "$subject"
    if [[ "$uri" == https://spdx.dev/Document/v2.3 && "$platform" != index ]]; then
      sbom_hash=$(python3 -c 'import json,hashlib; a=json.load(open("accepted.json")); hs={hashlib.sha256(json.dumps(x,sort_keys=True,separators=(",",":")).encode()).hexdigest() for x in a}; assert len(hs)==1; print(hs.pop())')
    elif [[ "$uri" == https://sphr2k.github.io/ci/vulnerability-result/v1 ]]; then
      jq -e --arg hash "$sbom_hash" 'length>0 and all(.[]; .sbomSha256==$hash)' accepted.json >/dev/null
    fi
  done
  if [[ "$mode" == all && "$kind" == cli && "$platform" != index ]]; then
    local blob archive path
    read -r archive blob < <(jq -er 'select(.artifactType=="application/vnd.mise.tool.v1" and (.layers|length)==1)|.layers[0]|select(.mediaType=="application/gzip" and (.annotations["org.opencontainers.image.title"]|test("^[A-Za-z0-9_][A-Za-z0-9_.-]*[.]tar[.]gz$")))|[.annotations["org.opencontainers.image.title"],.digest]|@tsv' manifest.json)
    path="$archive"
    if [[ -n "${RELEASE_CLI_ARCHIVES:-}" ]]; then
      path="$RELEASE_CLI_ARCHIVES/$archive"
    else
      oras blob fetch --output "$path" "$image@$blob"
    fi
    [[ "$(sha256sum "$path" | cut -d' ' -f1)" == "${blob#sha256:}" ]]
    gh attestation verify "$path" --custom-trusted-root "$work/trusted_root.jsonl" --repo "$GITHUB_REPOSITORY" --source-digest "$GITHUB_SHA" --source-ref "$GITHUB_REF" --signer-workflow "${workflow%@*}" --signer-digest "$revision" --deny-self-hosted-runners >/dev/null
  fi
)
children=$(jq -er '.manifests[]|[.digest,(.platform.os+"/"+.platform.architecture)]|@tsv' index.json)
workers=()
if [[ "$mode" == all ]]; then
  verify_subject "$root" index &
  workers+=("$!")
fi
while IFS=$'\t' read -r digest platform; do
  verify_subject "$digest" "$platform" &
  workers+=("$!")
done <<< "$children"

failed=0
for worker in "${workers[@]}"; do
  wait "$worker" || failed=1
done
exit "$failed"

