#!/usr/bin/env bash
# Identical bytes are attested after qualification and verified before signing.
set -euo pipefail

kind=${1:?kind}
image=${2:?image}
digest=${3:?root digest}
matrix=${4:?platform matrix}
qualification=${5:?qualification mode}
[[ "$kind" == cli || "$kind" == image ]]
[[ "$image" =~ ^ghcr[.]io/[a-z0-9_.-]+/[a-z0-9_.-]+$ && "$digest" =~ ^sha256:[a-f0-9]{64}$ ]]
[[ "$qualification" == native || "$qualification" == archives ]]
jq -enS --arg kind "$kind" --arg image "$image" --arg digest "$digest" \
    --argjson matrix "$matrix" --arg qualification "$qualification" \
    --arg source "$GITHUB_SHA" --arg run "$GITHUB_RUN_ID" --arg attempt "$GITHUB_RUN_ATTEMPT" \
    '{schema:1,kind:$kind,image:$image,digest:$digest,matrix:$matrix,qualification:$qualification,
      source:$source,run:$run,attempt:$attempt}'
