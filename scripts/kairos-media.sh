#!/usr/bin/env bash
# Build generic installation media. Release authorization is the caller's responsibility.
set -euo pipefail
if [[ $# != 5 ]]; then
    echo "Usage: $0 image@sha256:digest iso|qcow2|rpi4-raw amd64|arm64 disk-size-MB output" >&2
    exit 2
fi
image=$1 format=$2 arch=$3 size=$4 output=$5
[[ $image =~ ^[^[:space:]@]+@sha256:[a-f0-9]{64}$ ]] || exit 2
case "$format/$arch" in rpi4-raw/arm64) [[ $image == ghcr.io/sphr2k/platform/kairos-k3s-rpi4@* ]] || exit 2 ;; iso/amd64|iso/arm64|qcow2/amd64|qcow2/arm64) ;; *) exit 2 ;; esac
[[ $size =~ ^[0-9]+$ && ${#size} -le 6 ]] || exit 2
(( 10#$size >= 12000 && 10#$size <= 200000 )) || exit 2
# Refuse to mix artifacts from different builds.
mkdir "$output"
output=$(cd "$output" && pwd -P)
name="kairos-edge-$arch"
if [[ $image == ghcr.io/sphr2k/platform/kairos-podman@* ]]; then name="kairos-podman-$arch"; fi
auroraboot=quay.io/kairos/auroraboot:v4.7.0@sha256:cba8ccbc0914e439945b1d370e609c4ce70d5f1c1533d34506581243f3824899
docker pull --platform "linux/$arch" "$image"
[[ $(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image") == "linux/$arch" ]]
if [[ $format == rpi4-raw ]]; then
    docker run --rm --privileged -v "$output:/output" -v /var/run/docker.sock:/var/run/docker.sock \
        "$auroraboot" --set disable_http_server=true --set disable_netboot=true --set state_dir=/output \
        --set disk.raw=true --set arch=arm64 --set "container_image=oci:$image"
    disks=("$output"/*.raw)
    [[ ${#disks[@]} == 1 && -s ${disks[0]} ]]
    offset=$(sfdisk --json "${disks[0]}" | jq -er '.partitiontable | .sectorsize * .partitions[0].start')
    for file in start4.elf bcm2711-rpi-4-b.dtb u-boot.bin EFI/BOOT/bootaa64.efi; do
        mdir -i "${disks[0]}@@$offset" "::/$file" >/dev/null
    done
elif [[ $format == iso ]]; then
    if [[ $image == ghcr.io/sphr2k/platform/kairos-k3s@* ]]; then name="kairos-k3s-$arch"; fi
    docker tag "$image" kairos-verified:local
    docker run --rm --platform "linux/$arch" -v "$output:/output" -v /var/run/docker.sock:/var/run/docker.sock \
        "$auroraboot" build-iso --override-name "$name" --output /output oci:kairos-verified:local
    images=("$output"/*.iso)
    if [[ ${#images[@]} -ne 1 || ! -f "${images[0]}" ]]; then
      echo 'Expected one ISO from AuroraBoot.' >&2
      exit 1
    fi
    iso=${images[0]}
    config_entry=$(xorriso -abort_on FAILURE -indev "$iso" -find / -wholename /config.yaml -exec echo --)
    if [[ -n "$config_entry" ]]; then
      # AuroraBoot creates an empty placeholder when no cloud-config is supplied.
      config="$output/iso-config.yaml"
      xorriso -abort_on FAILURE -osirrox on -indev "$iso" -extract /config.yaml "$config" -end
      if [[ -s "$config" ]]; then
        echo 'Expected a generic ISO without embedded host configuration.' >&2
        exit 1
      fi
    fi
    boot_entries=$(xorriso -indev "$iso" -report_el_torito plain)
    if [[ $arch == amd64 ]]; then
        grep -Eq 'El Torito boot img.* BIOS ' <<< "$boot_entries"
    fi
    grep -Eq 'El Torito boot img.* UEFI ' <<< "$boot_entries"
    rm -f "$output/iso-config.yaml"
else
    # Pre-populate active/passive state; do not rely on recovery auto-reset.
    # Keep recovery and the default three state slots for future A/B upgrades.
    docker run --rm --privileged --platform "linux/$arch" --entrypoint /bin/bash \
        -v "$output:/output" -v /var/run/docker.sock:/var/run/docker.sock "$auroraboot" -euc '
        state=$(mktemp -d)
        # Without a cloud-config AuroraBoot adds the user "kairos" with that password.
        printf "#cloud-config\n" > "$state/empty.yaml"
        /usr/bin/auroraboot --set disable_http_server=true --set disable_netboot=true \
            --set disk.efi=true --set disk.boot_active=true --set "disk.size=$2" \
            --set "container_image=$1" --set "state_dir=$state" \
            --cloud-config "$state/empty.yaml"
        shopt -s nullglob
        disks=("$state"/*.raw)
        [[ ${#disks[@]} == 1 && -s ${disks[0]} ]]
        cp --reflink=never --sparse=never "${disks[0]}" /output/disk.raw
        cmp "${disks[0]}" /output/disk.raw
    ' -- "$image" "$size"
    qemu-img convert -f raw -O qcow2 "$output/disk.raw" "$output/$name.qcow2"
    qemu-img resize "$output/$name.qcow2" "${size}M"
    qemu-img check -f qcow2 "$output/$name.qcow2"
    rm "$output/disk.raw"
    sha=$(openssl dgst -sha256 -r "$output/$name.qcow2" | awk '{print $1}')
    jq -n --arg arch "$arch" --arg file "$name.qcow2" --arg image "$image" --arg sha "$sha" \
        '{schema_version:1, architecture:$arch, firmware:"uefi", format:"qcow2", file:$file, host_image:$image, qcow2_sha256:$sha}' > "$output/artifact.json"
fi
printf '%s\n' "$image" > "$output/OCI_IMAGE"
(cd "$output"
 files=(*)
 for file in "${files[@]}"; do openssl dgst -sha256 -r "$file"; done > SHA256SUMS
)
