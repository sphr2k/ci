#!/usr/bin/env bash
# Exercise the real OCI layout and pre-signing boundary without network or OIDC.
set -euo pipefail
base=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
export REAL_ORAS FIXTURE="$work"
REAL_ORAS=$(command -v oras)
export GITHUB_REPOSITORY=Example/Project GITHUB_REF=refs/heads/main GITHUB_REF_PROTECTED=true GITHUB_EVENT_NAME=push
printf 'receipt\n' > receipt.json
hash=$(sha256sum receipt.json | cut -d' ' -f1)
export EXPECTED="ghcr.io/example/project-evidence:file-$hash"
cat > oras <<'STUB'
#!/usr/bin/env bash
set -eu
case $1 in
  push)
    [[ $8 == "$EXPECTED" ]] || exit 1
    "$REAL_ORAS" push --oci-layout "${@:2:6}" "$FIXTURE/layout:receipt" "$9" >/dev/null
    cp manifest.json "$FIXTURE/manifest.json" ;;
  resolve)
    [[ $2 == "$EXPECTED" ]] || exit 1
    if [[ -n ${MISMATCH:-} ]]; then echo wrong; else "$REAL_ORAS" resolve --oci-layout "$FIXTURE/layout:receipt"; fi ;;
  *) exit 1 ;;
esac
STUB
cat > node <<'STUB'
#!/usr/bin/env bash
printf '%s %s\n' "$2" "$3" > "$FIXTURE/sign-request"
exit 42
STUB
chmod +x node oras
export PATH="$work:$PATH"
publish() {
  "$base/publish.sh" --file "$work/receipt.json" sphr2k/ci/.github/workflows/go-oci.yml 1111111111111111111111111111111111111111
}
for mode in pull_request bad_digest; do
  if [[ $mode == pull_request ]]; then
    if GITHUB_EVENT_NAME=pull_request publish; then exit 1; fi
    test ! -e manifest.json
  else
    if (export MISMATCH=1; publish); then exit 1; fi
    test -s manifest.json
  fi
  test ! -e sign-request
done
for attempt in 1 2; do
  status=0
  publish || status=$?
  test "$status" = 42
  grep -Fxq "receipt.json sha256:$hash" sign-request
  jq -e --arg hash "$hash" '.artifactType == "application/vnd.sphr2k.ci.file.v1" and
    (.layers | length) == 1 and .layers[0].digest == ("sha256:" + $hash)' manifest.json >/dev/null
  mv manifest.json "manifest-$attempt.json"
  rm sign-request
done
cmp manifest-1.json manifest-2.json

export GITHUB_REF=refs/tags/v1.2.3
if publish; then exit 1; fi
test ! -e sign-request
status=0
"$base/publish.sh" --file "$work/receipt.json" sphr2k/ci/.github/workflows/go-cli.yml 1111111111111111111111111111111111111111 || status=$?
test "$status" = 42
test -s sign-request

export GITHUB_REF=refs/heads/main GITHUB_EVENT_NAME=schedule
rm sign-request
if "$base/publish.sh" --file "$work/receipt.json" sphr2k/ci/.github/workflows/platform-kairos-approve.yml 1111111111111111111111111111111111111111; then exit 1; fi
test ! -e sign-request
status=0
publish || status=$?
test "$status" = 42
test -s sign-request
