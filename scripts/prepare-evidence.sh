#!/usr/bin/env bash
# Called only from the reviewed CI checkout, in an isolated evidence job.
set -euo pipefail
kind=${1:?kind}; image=${2:?image}; root=${3:?root}; subject=${4:?subject}; platform=${5:?platform}; workflow=${6:?workflow}
[[ "$kind" == cli || "$kind" == image || "$kind" == docker-image ]]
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
# Refresh the official database while Syft reads the immutable subject. The
# scanner still validates the refreshed database and signs only a passing scan.
if [[ "${PREPARED_GRYPE:-}" == true ]]; then
  export GRYPE_DB_CACHE_DIR="${RUNNER_TEMP:?}/grype-protected"
else
  grype db update &
  database_pid=$!
  trap 'kill "$database_pid" 2>/dev/null || true; wait "$database_pid" 2>/dev/null || true' EXIT
fi
if [[ "$kind" == cli ]]; then
  oras manifest fetch "$image@$subject" > evidence/manifest.json
  read -r archive blob size < <(jq -er '
    select(.schemaVersion==2 and .mediaType=="application/vnd.oci.image.manifest.v1+json" and .artifactType=="application/vnd.mise.tool.v1" and (.layers|length)==1) |
    .layers[0] | select(.mediaType=="application/gzip" and (.digest|test("^sha256:[0-9a-f]{64}$")) and .size>0 and .size<=134217728 and (.annotations["org.opencontainers.image.title"]|test("^[A-Za-z0-9_][A-Za-z0-9_.-]*[.]tar[.]gz$"))) |
    [.annotations["org.opencontainers.image.title"],.digest,.size]|@tsv' evidence/manifest.json)
  oras blob fetch --output "evidence/$archive" "$image@$blob"
  [[ "$(sha256sum "evidence/$archive" | cut -d' ' -f1)" == "${blob#sha256:}" && "$(wc -c < "evidence/$archive" | tr -d ' ')" == "$size" ]]
  printf 'archive=evidence/%s\n' "$archive" >> "${GITHUB_OUTPUT:?}"
  syft scan "file:evidence/$archive" -o spdx-json=evidence/sbom.json
else
  syft scan "registry:$image@$subject" -o spdx-json=evidence/sbom.json
fi
jq -e '.spdxVersion=="SPDX-2.3" and (.packages|length)>0' evidence/sbom.json >/dev/null
if [[ -n "${database_pid:-}" ]]; then
  wait "$database_pid"
  trap - EXIT
fi
# A failing refresh or scan cannot generate a passed assessment.
GRYPE_DB_AUTO_UPDATE=false grype sbom:evidence/sbom.json --fail-on high -o json > evidence/grype.json
python3 - <<'PY' > evidence/vulnerability.json
import json, hashlib, subprocess
def canonical_hash(path):
    with open(path) as f:
        return hashlib.sha256(json.dumps(json.load(f),sort_keys=True,separators=(",",":")).encode()).hexdigest()
print(json.dumps({"result":"PASSED","threshold":"high","sbomSha256":canonical_hash("evidence/sbom.json"),"reportSha256":canonical_hash("evidence/grype.json"),"scanner":subprocess.check_output(["grype","version"],text=True)}))
PY

