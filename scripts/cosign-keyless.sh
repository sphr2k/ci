#!/usr/bin/env bash
# Keyless Cosign signing and verification for one immutable OCI subject.
# Public Sigstore (Fulcio + Rekor) is preferred. Only after it failed three
# times does signing use GitHub's Sigstore instance (Fulcio + RFC 3161 TSA,
# no transparency log), with a workflow warning. Verification accepts either
# instance with the same identity policy. See docs/evidence.md.
set -euo pipefail
mode=${1:?sign or verify}; ref=${2:?image@digest}; shift 2
[[ "$ref" =~ ^[^@[:space:]]+@sha256:[0-9a-f]{64}$ ]] || { echo "not an immutable reference: $ref" >&2; exit 2; }
base=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# GitHub's trusted root from GitHub's TUF repository, via the pinned GitHub CLI.
# SIGSTORE_TRUSTED_ROOTS may name an already fetched `gh attestation trusted-root` file.
github_root() {
  local roots=${SIGSTORE_TRUSTED_ROOTS:-}
  if [[ -z "$roots" ]]; then
    roots="$work/trusted_root.jsonl"
    XDG_CACHE_HOME="$work/gh-cache" gh attestation trusted-root > "$roots"
  fi
  jq -c 'select(.certificateAuthorities[0].subject.organization == "GitHub, Inc.")' "$roots" > "$work/github.json"
  [[ "$(wc -l < "$work/github.json")" -eq 1 ]] || { echo "expected exactly one GitHub trusted root" >&2; return 1; }
}

case "$mode" in
  sign)
    for attempt in 1 2 3; do
      cosign sign --yes "$ref" && exit 0
      sleep $((attempt * ${SIGSTORE_RETRY_DELAY:-15}))
    done
    echo "::warning title=GitHub Sigstore fallback::Public Sigstore signing failed three times; signing $ref with GitHub's Sigstore instance (no transparency log)."
    github_root
    cosign sign --yes --signing-config "$base/sigstore/github-signing-config.json" --trusted-root "$work/github.json" "$ref"
    ;;
  verify)
    # Callers pass the complete identity policy; both instances must satisfy it.
    cosign verify "$@" "$ref" && exit 0
    echo "Public Sigstore verification of $ref failed; trying GitHub's Sigstore instance." >&2
    github_root
    # GitHub's instance has no transparency or CT log; its signed timestamps are required instead.
    cosign verify --trusted-root "$work/github.json" --use-signed-timestamps \
      --insecure-ignore-tlog=true --insecure-ignore-sct=true "$@" "$ref"
    ;;
  *) echo "unknown mode: $mode" >&2; exit 2 ;;
esac
