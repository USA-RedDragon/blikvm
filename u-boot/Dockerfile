FROM alpine@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS src-trusted-firmware-a

RUN apk add --no-cache \
    git

WORKDIR /usr/src

# renovate: datasource=git-tags depName=https://review.trustedfirmware.org/TF-A/trusted-firmware-a
ARG ARM_TRUSTED_FIRMWARE_VERSION=v2.15.0

RUN git clone --branch ${ARM_TRUSTED_FIRMWARE_VERSION} --depth 1 --single-branch https://review.trustedfirmware.org/TF-A/trusted-firmware-a

FROM alpine@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS src-uboot

RUN apk add --no-cache \
    git

WORKDIR /usr/src

# renovate: datasource=github-tags extractVersion=^v(?<version>.*)$ versioning=regex depName=u-boot/u-boot
ARG UBOOT_VERSION=2026.10

RUN git clone --branch v${UBOOT_VERSION} --depth 1 --single-branch https://github.com/u-boot/u-boot.git

FROM alpine@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS build-trusted-firmware-a

RUN apk add --no-cache \
    make \
    gcc-aarch64-none-elf

COPY --from=src-trusted-firmware-a /usr/src/trusted-firmware-a /usr/src/trusted-firmware-a

WORKDIR /usr/src/trusted-firmware-a

ENV CROSS_COMPILE=aarch64-none-elf-

RUN make -j$(nproc) PLAT=sun50i_h616 bl31

RUN mkdir -p /out && cp build/sun50i_h616/release/bl31.bin /out/bl31.bin

FROM alpine@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS build-uboot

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
    bash

COPY --from=src-uboot /usr/src/u-boot /usr/src/u-boot
COPY --from=build-trusted-firmware-a /out/bl31.bin /usr/src/u-boot/bl31.bin

WORKDIR /usr/src/u-boot

ENV BL31=/usr/src/u-boot/bl31.bin
ENV SCP=/dev/null
ENV HOSTCC=clang
ENV CC=clang
ENV CROSS_COMPILE=aarch64-none-elf-
ENV LD=ld.lld

COPY mangopi_mcore_defconfig /usr/src/u-boot/configs/mangopi_mcore_defconfig
COPY sun50i-h616-mangopi-mcore.dts /usr/src/u-boot/dts/upstream/src/arm64/allwinner/sun50i-h616-mangopi-mcore.dts
RUN make -j$(nproc) mangopi_mcore_defconfig
RUN make -j$(nproc)

RUN mkdir -p /out && cp u-boot-sunxi-with-spl.bin /out/u-boot-sunxi-with-spl.bin

FROM alpine@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

COPY --from=build-uboot /out/u-boot-sunxi-with-spl.bin /u-boot-sunxi-with-spl.bin

ENTRYPOINT [ "sh", "-c", "exec cp -v /u-boot-sunxi-with-spl.bin /out/" ]
