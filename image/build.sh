#!/bin/bash
set -euo pipefail

OUT="$(realpath "${1:?usage: image/build.sh OUTDIR}")"
REPO="$(cd "$(dirname "$0")/.." && pwd)"
: "${BUILD_ID:=$(git -C "$REPO" describe --always --dirty 2>/dev/null || echo unknown)}"
: "${SOURCE_DATE_EPOCH:=$(git -C "$REPO" log -1 --format=%ct 2>/dev/null || date +%s)}"
export BUILD_ID SOURCE_DATE_EPOCH

rm -rf "$OUT/keys" "$OUT/blikvmd-root" "$OUT/blikvmd-build"
mkdir -p "$OUT/blikvmd-root"

if [ -f "$REPO/blikvmd/Dockerfile" ]; then
    COMMIT="$(git -C "$REPO" rev-parse --short HEAD 2>/dev/null || echo none)"
    docker buildx build --platform linux/arm64 --target rootfs --build-arg VERSION="$BUILD_ID" --build-arg COMMIT="$COMMIT" --output "type=local,dest=$OUT/blikvmd-build" "$REPO/blikvmd"
    install -D -m 0755 "$OUT/blikvmd-build/usr/sbin/blikvmd" "$OUT/blikvmd-root/usr/sbin/blikvmd"
    if [ -d "$OUT/blikvmd-build/etc/blikvmd" ]; then
        mkdir -p "$OUT/blikvmd-root/etc"
        cp -r "$OUT/blikvmd-build/etc/blikvmd" "$OUT/blikvmd-root/etc/"
    fi
    rm -rf "$OUT/blikvmd-build"
fi

docker buildx build --platform linux/arm64 --load -t blikvm-rootfs \
    --build-context blikvmd="$OUT/blikvmd-root" \
    "$REPO/rootfs"
CID="$(docker create --platform linux/arm64 blikvm-rootfs)"
docker export -o "$OUT/rootfs.tar" "$CID"
docker rm "$CID" >/dev/null

docker buildx build --load -t blikvm-rootfs-image "$REPO/image"
docker run --rm \
    -v "$OUT:/out" -v "$REPO:/src:ro" \
    -e BUILD_ID -e SOURCE_DATE_EPOCH -e DISK_ID \
    -e HOST_UID="$(id -u)" -e HOST_GID="$(id -g)" \
    blikvm-rootfs-image
