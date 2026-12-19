#!/usr/bin/env bash
set -euo pipefail
repo=${1:?repository required}
name=${2-}
coordinated=${3:?coordinated flag required}
[[ "$repo" =~ ^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$ ]] || exit 1
[[ "$coordinated" == true || "$coordinated" == false ]] || exit 1
if [[ -n "$name" ]]; then
  [[ "$coordinated" == false && "$name" =~ ^[a-z0-9]+([._-][a-z0-9]+)*$ ]] || exit 1
  suffix="/$name"
else
  suffix=''
fi
printf 'ghcr.io/%s%s\n' "$(printf %s "$repo" | tr '[:upper:]' '[:lower:]')" "$suffix"
