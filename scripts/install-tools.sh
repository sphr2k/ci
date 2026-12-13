#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
mise trust
mise install --locked "$@"
for tool in "$@"; do
  binary="$tool"
  if [[ "$tool" == opentofu ]]; then
    binary=tofu
  fi
  path="$(mise which "$binary")"
  [[ "$path" == /* && -x "$path" ]]
  dirname "$path" >> "${GITHUB_PATH:?}"
done

