#!/bin/bash

set -euo pipefail

sudo rm -rf out
mkdir -p out
docker build -t kernel kernel
docker run --rm -v $(pwd)/out:/out kernel

docker build -t u-boot u-boot
docker run --rm -v $(pwd)/out:/out u-boot
docker build -t blikvmd --build-arg VERSION="$(git describe --always --dirty)" blikvmd
docker run --rm -v $(pwd)/out:/out blikvmd

./image/build.sh out

# if /run/media/reddragon/armbian_root exists
if [ -d "/run/media/reddragon/armbian_root" ]; then
    sudo cp -v out/Image /run/media/reddragon/armbian_root/boot/
    sudo cp -v out/sun50i-h616-mangopi-mcore.dtb /run/media/reddragon/armbian_root/boot/
    sudo cp -v out/boot.existing.scr /run/media/reddragon/armbian_root/boot/boot.scr
    sudo cp -v out/boot.existing.cmd /run/media/reddragon/armbian_root/boot/boot.cmd
    sudo cp -r -v out/firmware/* /run/media/reddragon/armbian_root/lib/firmware/
    sudo cp -r -v out/modules/lib/modules /run/media/reddragon/armbian_root/lib/
    # The module index must come from the rootfs's own kmod: Jammy's kmod 29
    # cannot read modules.builtin.alias.bin written by the builder's newer kmod.
    KVER="$(ls out/modules/lib/modules)"
    docker run --rm -v /run/media/reddragon/armbian_root:/rootfs ubuntu:22.04 \
        sh -c "apt-get -qq update && apt-get -qq install -y kmod >/dev/null && depmod -b /rootfs ${KVER}"
fi
