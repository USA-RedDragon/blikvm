#!/bin/bash
set -euo pipefail

OUT="$(realpath "${1:?usage: image/build.sh OUTDIR}")"
REPO="$(cd "$(dirname "$0")/.." && pwd)"
: "${AUTHORIZED_KEYS:=$HOME/.ssh/id_ed25519.pub $HOME/.ssh/id_blikvm.pub}"
: "${BUILD_ID:=$(git -C "$REPO" describe --always --dirty 2>/dev/null || echo unknown)}"
: "${SOURCE_DATE_EPOCH:=$(git -C "$REPO" log -1 --format=%ct 2>/dev/null || date +%s)}"
export BUILD_ID SOURCE_DATE_EPOCH

rm -rf "$OUT/keys" "$OUT/blikvmd-root" "$OUT/blikvmd-build"
mkdir -p "$OUT/keys" "$OUT/blikvmd-root"
cat $AUTHORIZED_KEYS >"$OUT/keys/authorized_keys"

if [ -f "$REPO/blikvmd/Dockerfile" ]; then
    docker buildx build --platform linux/arm64 --target rootfs --build-arg VERSION="$BUILD_ID" --output "type=local,dest=$OUT/blikvmd-build" "$REPO/blikvmd"
    install -D -m 0755 "$OUT/blikvmd-build/usr/sbin/blikvmd" "$OUT/blikvmd-root/usr/sbin/blikvmd"
    if [ -d "$OUT/blikvmd-build/etc/blikvmd" ]; then
        mkdir -p "$OUT/blikvmd-root/etc"
        cp -r "$OUT/blikvmd-build/etc/blikvmd" "$OUT/blikvmd-root/etc/"
    fi
    rm -rf "$OUT/blikvmd-build"
fi

docker buildx build --platform linux/arm64 --load -t blikvm-rootfs \
    --build-context keys="$OUT/keys" \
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
