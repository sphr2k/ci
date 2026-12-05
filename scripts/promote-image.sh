#!/usr/bin/env bash
# Called by the protected, serialized Go OCI promotion job after verification.
set -euo pipefail

image=${1:?image}
root=${2:?verified index digest}
repo=${GITHUB_REPOSITORY:?}
commit=${GITHUB_SHA:?}
repository=$(printf '%s' "$repo" | tr '[:upper:]' '[:lower:]')
if [[ "$image" != "ghcr.io/$repository" || ! "$root" =~ ^sha256:[a-f0-9]{64}$ ||
      ! "$commit" =~ ^[a-f0-9]{40}$ || "${GITHUB_REF:?}" != refs/heads/main ]]; then
  echo "Invalid OCI promotion context" >&2
  exit 2
fi

require_current_main() {
  local head
  head=$(gh api "repos/$repo/commits/main" --jq .sha) || return
  if [[ "$head" != "$commit" ]]; then
    echo "Verified candidate is no longer the head of main" >&2
    return 1
  fi
}

require_alias() {
  local tag=$1 actual
  actual=$(oras resolve "$image:$tag") || return
  if [[ "$actual" != "$root" ]]; then
    printf 'Unexpected digest for %s:%s\n' "$image" "$tag" >&2
    return 1
  fi
}

require_current_main || exit 1
tags=$(oras repo tags "$image")
if ! grep -Fxq -- "$commit" <<< "$tags"; then
  oras tag "$image@$root" "$commit"
fi
require_alias "$commit" || exit 1

require_current_main || exit 1
oras tag "$image@$root" latest
require_alias latest || exit 1
