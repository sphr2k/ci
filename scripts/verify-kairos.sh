#!/usr/bin/env bash
# Verify one immutable image under a single pair of pinned signer roles.
set -euo pipefail
image=${1:?image}
digest=${2:?digest}
revision=${3:?signer revision}
role=${4:?role}
[[ $image == ghcr.io/sphr2k/incus-ops/kairos || $image == ghcr.io/sphr2k/incus-ops/kairos-ingress ]]
[[ $digest =~ ^sha256:[a-f0-9]{64}$ && $revision =~ ^[a-f0-9]{40}$ ]]
case $role in
  release) type=https://slsa.dev/provenance/v1 ;;
  approve) type=https://github.com/sphr2k/ci/blob/main/docs/evidence.md#kairos-deployment-approval-v1 ;;
  *) exit 2 ;;
esac
gh attestation verify "oci://$image@$digest" --bundle-from-oci --repo sphr2k/incus-ops \
  --source-ref refs/heads/main --cert-oidc-issuer https://token.actions.githubusercontent.com \
  --signer-digest "$revision" --deny-self-hosted-runners --predicate-type "$type" \
  --signer-workflow "sphr2k/ci/.github/workflows/kairos-$role.yml" --format json |
  jq -e --arg image "$image" --arg digest "${digest#sha256:}" --arg type "$type" --arg role "$role" '
    any(.[].verificationResult;
        .statement.predicateType == $type and
        any(.statement.subject[]; .name == $image and .digest.sha256 == $digest) and
        ($role == "release" or (
          .statement.predicate as $p |
          $p.channel == "standalone" and
          ($p.sequence | type == "number" and . > 0 and . == floor) and
          ($p.approvalRun | test("^https://github[.]com/sphr2k/incus-ops/actions/runs/[1-9][0-9]*$")) and
          (.signature.certificate.runInvocationURI |
             test("/attempts/[1-9][0-9]*$") and split("/attempts/")[0] == $p.approvalRun))))' >/dev/null
