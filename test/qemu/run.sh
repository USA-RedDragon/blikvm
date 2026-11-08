#!/bin/bash
set -euo pipefail

OUT="$(realpath "${1:?usage: test/qemu/run.sh OUTDIR WORKDIR}")"
WORK="$(realpath "${2:?usage: test/qemu/run.sh OUTDIR WORKDIR}")"
KEY="${TEST_KEY:-$HOME/.ssh/id_blikvm}"
HERE="$(cd "$(dirname "$0")" && pwd)"

mkdir -p "$WORK"
docker buildx build --load -t blikvm-rootfs-qemu "$HERE"
docker run --rm --name blikvm-rootfs-qemu-test \
    ${QEMU_CPUS:+--cpuset-cpus "$QEMU_CPUS"} \
    -v "$OUT:/out:ro" -v "$WORK:/work" -v "$KEY:/keys/id_blikvm:ro" \
    blikvm-rootfs-qemu
