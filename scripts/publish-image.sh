#!/usr/bin/env bash
# Publish DIR/<arch>/image.tar for each platform as IMAGE:TAG and print the digest.
set -euo pipefail
shopt -s inherit_errexit
image=$1 tag=$2 platforms=$3 dir=$4

push() { # archive tag
  local digest remote
  skopeo copy --all --preserve-digests "oci-archive:$1" "docker://$image:$2" >&2
  digest=$(skopeo inspect --raw "oci-archive:$1" | sha256sum | cut -d ' ' -f 1)
  remote=$(skopeo inspect --raw "docker://$image:$2" | sha256sum | cut -d ' ' -f 1)
  test "$digest" = "$remote"
  printf 'sha256:%s\n' "$digest"
}

IFS=, read -ra list <<< "$platforms"
if [[ ${#list[@]} == 1 ]]; then
  push "$dir/${list[0]#linux/}/image.tar" "$tag"
  exit
fi

sources=() tested=''
for platform in "${list[@]}"; do
  arch=${platform#linux/}
  digest=$(push "$dir/$arch/image.tar" "$tag-$arch")
  sources+=("$image@$digest")
  tested+=$(skopeo inspect --raw "oci-archive:$dir/$arch/image.tar" | jq -r '.manifests[].digest')$'\n'
done
docker buildx imagetools create --tag "$image:$tag" "${sources[@]}" >&2
index=$(mktemp)
skopeo inspect --raw "docker://$image:$tag" > "$index"
# The shared index must hold exactly the manifests that were built and tested.
test "$(jq -r '.manifests[].digest' "$index" | sort)" = "$(printf '%s' "$tested" | sort)"
printf 'sha256:%s\n' "$(sha256sum "$index" | cut -d ' ' -f 1)"
