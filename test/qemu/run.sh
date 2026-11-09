#!/bin/bash
set -euo pipefail

OUT="$(realpath "${1:?usage: test/qemu/run.sh OUTDIR WORKDIR}")"
WORK="$(realpath "${2:?usage: test/qemu/run.sh OUTDIR WORKDIR}")"
KEY="${TEST_KEY:-$HOME/.ssh/id_blikvm}"
HERE="$(cd "$(dirname "$0")" && pwd)"
IMAGE="${QEMU_IMAGE:-blikvm-rootfs-qemu}"
NAME="${QEMU_NAME:-blikvm-rootfs-qemu-test}"

mkdir -p "$WORK"
docker buildx build --load -t "$IMAGE" "$HERE"
docker run --rm --name "$NAME" \
    ${QEMU_CPUS:+--cpuset-cpus "$QEMU_CPUS"} \
    -v "$OUT:/out:ro" -v "$WORK:/work" -v "$KEY:/keys/id_blikvm:ro" \
    "$IMAGE"
