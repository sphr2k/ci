#!/usr/bin/env bash
# Called only from the reviewed CI checkout, in an isolated evidence job.
set -euo pipefail
kind=${1:?kind}; image=${2:?image}; root=${3:?root}; subject=${4:?subject}; platform=${5:?platform}; workflow=${6:?workflow}
[[ "$kind" == cli || "$kind" == image || "$kind" == docker-image || "$kind" == provider ]]
[[ "$image" =~ ^ghcr[.]io/[a-z0-9_.-]+/[a-z0-9_.-]+(/[a-z0-9_.-]+)*$ && "$root" =~ ^sha256:[0-9a-f]{64}$ && "$subject" =~ ^sha256:[0-9a-f]{64}$ ]]
base=$(cd "$(dirname "$0")" && pwd)
mkdir -p evidence
oras manifest fetch "$image@$root" > evidence/index.json
python3 "$base/evidence.py" test "$kind" "$platform" "$GITHUB_REPOSITORY" "$GITHUB_SHA" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" "$workflow" --cli-qualification "${CLI_QUALIFICATION:-native}" > evidence/test.json
if [[ "$platform" == index ]]; then
  [[ "$root" == "$subject" ]]
  python3 "$base/evidence.py" inventory "$kind" "$image" "$root" evidence/index.json > evidence/sbom.json
  exit
fi
jq -e --arg p "$platform" --arg d "$subject" '[.manifests[]|select((.platform.os+"/"+.platform.architecture)==$p and .digest==$d)]|length==1' evidence/index.json >/dev/null
if [[ "$kind" == cli || "$kind" == provider ]]; then
  archive=$(python3 "$base/evidence.py" archive "$kind" "$image" "$subject" evidence)
  printf 'archive=%s\n' "$archive" >> "${GITHUB_OUTPUT:?}"
  syft scan "file:$archive" -o spdx-json=evidence/sbom.json
else
  syft scan "registry:$image@$subject" -o spdx-json=evidence/sbom.json
fi
jq -e '.spdxVersion=="SPDX-2.3" and (.packages|length)>0' evidence/sbom.json >/dev/null
