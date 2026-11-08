FROM alpine:3.24.4 AS src-uboot

RUN apk add --no-cache \
    git

WORKDIR /usr/src

# renovate: datasource=github-tags extractVersion=^v(?<version>.*)$ versioning=regex depName=u-boot/u-boot
ARG UBOOT_VERSION=2026.10

RUN git clone --branch v${UBOOT_VERSION} --depth 1 --single-branch https://github.com/u-boot/u-boot.git

FROM alpine:3.24.4 AS build-uboot

RUN apk add --no-cache \
    make \
    clang \
    llvm \
    lld \
    bison \
    flex \
    python3 \
    python3-dev \
    py3-setuptools \
    swig \
    gcc-aarch64-none-elf \
    openssl-dev \
    gnutls-dev \
    util-linux-dev \
    bash

COPY --from=src-uboot /usr/src/u-boot /usr/src/u-boot

WORKDIR /usr/src/u-boot

ENV HOSTCC=clang
ENV CC=clang
ENV CROSS_COMPILE=aarch64-none-elf-
ENV LD=ld.lld

COPY u-boot.config /usr/src/u-boot/blikvm-qemu.config
RUN make qemu_arm64_defconfig \
    && cat blikvm-qemu.config >> .config \
    && make olddefconfig \
    && make -j8 \
    && mkdir -p /out && cp u-boot.bin /out/u-boot.bin

FROM alpine:3.24.4 AS virt

RUN apk add --no-cache \
    cpio \
    gzip

# Alpine's linux-virt kernel, used only for the QEMU test: our H616 kernel has no PCI or virtio-blk.
RUN mkdir -p /pkg && cd /pkg \
    && apk fetch --no-cache --arch aarch64 --keys-dir /usr/share/apk/keys/aarch64 \
       -X https://dl-cdn.alpinelinux.org/alpine/v3.24/main linux-virt busybox-static \
    && for p in *.apk; do tar -xzf "$p" 2>/dev/null; done; ls /pkg/boot /pkg/bin

COPY initramfs-init /initramfs/init
RUN set -e; cd /pkg/boot \
    && off=$(od -An -j8 -N4 -tu4 vmlinuz-virt | tr -d ' ') \
    && size=$(od -An -j12 -N4 -tu4 vmlinuz-virt | tr -d ' ') \
    && tail -c +$((off + 1)) vmlinuz-virt | head -c "$size" | gunzip > /Image \
    && kver=$(ls /pkg/lib/modules) \
    && mkdir -p /initramfs/bin /initramfs/modules /initramfs/proc /initramfs/sys /initramfs/dev /initramfs/newroot \
    && cp /pkg/bin/busybox.static /initramfs/bin/busybox \
    && for m in drivers/block/virtio_blk net/core/failover drivers/net/net_failover drivers/net/virtio_net \
                fs/squashfs/squashfs lib/crc/crc16 fs/mbcache fs/jbd2/jbd2 fs/ext4/ext4 fs/fat/fat fs/fat/vfat \
                fs/nls/nls_cp437 fs/nls/nls_ascii net/packet/af_packet drivers/char/hw_random/rng-core \
                drivers/char/hw_random/virtio-rng; do \
         gunzip -c /pkg/lib/modules/$kver/kernel/$m.ko.gz > /initramfs/modules/${m##*/}.ko; \
         echo ${m##*/} >> /initramfs/modules/order; \
       done \
    && chmod 0755 /initramfs/init \
    && cd /initramfs && find . | cpio -o -H newc --quiet | gzip -9 > /initrd

FROM alpine:3.24.4

RUN apk add --no-cache \
    qemu-system-aarch64 \
    python3 \
    openssh-client \
    mtools \
    sfdisk \
    squashfs-tools \
    coreutils

COPY --from=build-uboot /out/u-boot.bin /qemu/u-boot.bin
COPY --from=virt /Image /qemu/Image
COPY --from=virt /initrd /qemu/initrd
COPY test.py /qemu/test.py

ENTRYPOINT [ "python3", "-u", "/qemu/test.py" ]
