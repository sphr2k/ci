#!/usr/bin/env bash
# Use Grype's current upstream listing to authenticate a shared database archive.
set -euo pipefail
mode=${1:?expected download or import}
archive=${2:?expected archive path}
case "$mode" in
  download)
    entry=$(grype db list -o json | jq -er '
      map(select(.status == "active" and (.schemaVersion | startswith("v6.")))) |
      max_by(.built) | [.path, .checksum] | @tsv')
    IFS=$'\t' read -r path digest <<< "$entry"
    [[ "$path" =~ ^vulnerability-db_v6\.[0-9A-Za-z.:_+-]+[.]tar[.]zst$ && "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]
    curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
      --retry 2 --max-time 120 --output "$archive" "https://grype.anchore.io/databases/v6/$path"
    [[ "sha256:$(sha256sum "$archive" | cut -d' ' -f1)" == "$digest" ]]
    ;;
  import)
    digest="sha256:$(sha256sum "$archive" | cut -d' ' -f1)"
    grype db list -o json | jq -e --arg digest "$digest" '
      any(.[]; .status == "active" and (.schemaVersion | startswith("v6.")) and .checksum == $digest)' >/dev/null
    grype db import "$archive"
    ;;
  *) exit 2 ;;
esac
