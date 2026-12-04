#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
mise trust
mise install --locked "$@"
for tool in "$@"; do
  dirname "$(mise which "$tool")" >> "${GITHUB_PATH:?}"
done

