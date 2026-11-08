#!/bin/sh
# Build the static arm64 ve-test into OUTDIR. The uapi header comes from
# the kernel patch, so the tool always matches the driver.
set -eu
OUT="$(realpath "${1:?usage: test/ve/build.sh OUTDIR}")"
DIR="$(cd "$(dirname "$0")" && pwd)"
TMP="$(mktemp -d "$OUT/.uapi.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT
sed -n 's/^+//p' "$DIR"/../../kernel/0012-uapi-add-the-Allwinner-H616-video-engine-interface.patch |
    sed -n '/^\/\* SPDX-License-Identifier: GPL-2.0-only WITH Linux-syscall-note \*\//,/^#endif \/\* _UAPI_LINUX_SUN50I_VE_H \*\//p' >"$TMP/sun50i-ve.h"
docker buildx build --platform linux/arm64 --build-context uapi="$TMP" \
    --output "type=local,dest=$OUT" "$DIR"
