FROM alpine@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS src

RUN apk add --no-cache \
    git

WORKDIR /usr/src

# renovate: datasource=git-tags depName=https://git.kernel.org/pub/scm/linux/kernel/git/stable/linux.git
ARG LINUX_VERSION=v7.3.3

RUN git clone --branch ${LINUX_VERSION} --depth 1 --single-branch git://git.kernel.org/pub/scm/linux/kernel/git/stable/linux.git
RUN cd linux && TZ=UTC git show -s --date=format-local:'%Y-%m-%d %H:%M:%S' --format=%cd HEAD > .kernel-version

FROM alpine@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS linux-firmware-src

# renovate: datasource=git-tags depName=https://git.kernel.org/pub/scm/linux/kernel/git/firmware/linux-firmware.git
ARG LINUX_FIRMWARE_VERSION=20240811

RUN apk add --no-cache \
    git

WORKDIR /usr/src

RUN git clone --branch ${LINUX_FIRMWARE_VERSION} --depth 1 --single-branch git://git.kernel.org/pub/scm/linux/kernel/git/firmware/linux-firmware.git

FROM alpine@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS wireless-regdb-src

# renovate: datasource=git-tags depName=https://git.kernel.org/pub/scm/linux/kernel/git/wens/wireless-regdb.git
ARG WIRELESS_REGDB_VERSION=master-2026-09-03

RUN apk add --no-cache \
    git

WORKDIR /usr/src

RUN git clone --branch ${WIRELESS_REGDB_VERSION} --depth 1 --single-branch git://git.kernel.org/pub/scm/linux/kernel/git/wens/wireless-regdb.git

FROM alpine@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS build

RUN apk add --no-cache \
    make \
    clang \
    bison \
    flex \
    lld \
    cpio \
    linux-headers \
    openssl-dev \
    llvm \
    findutils \
    coreutils \
    perl \
    openssl \
    python3 \
    zstd \
    tar \
    xz \
    rsync \
    patch \
    gcc \
    musl-dev \
    kmod

COPY --from=src /usr/src/linux /usr/src/linux
COPY 00*.patch /usr/src/patches/
RUN for p in /usr/src/patches/*.patch; do patch -p1 -d /usr/src/linux < "$p" || exit 1; done

COPY sun50i-h616-mangopi-mcore.dts /usr/src/linux/arch/arm64/boot/dts/allwinner/sun50i-h616-mangopi-mcore.dts
RUN echo "dtb-\$(CONFIG_ARCH_SUNXI) += sun50i-h616-mangopi-mcore.dtb" >> /usr/src/linux/arch/arm64/boot/dts/allwinner/Makefile

WORKDIR /usr/src/linux

ENV ARCH=arm64
ENV LLVM=1
ENV KBUILD_BUILD_VERSION=0
ENV KBUILD_BUILD_USER=linux
ENV KBUILD_BUILD_HOST=linux

COPY --from=linux-firmware-src /usr/src/linux-firmware/rtw88/rtw8723d_fw.bin extra-firmware/rtw88/rtw8723d_fw.bin
ADD --checksum=sha256:e3f98ddc0b15dae65c5661d6c8403a007f30e2f04bcb6170526da609e3fcfd05 \
    https://raw.githubusercontent.com/notro/panel-mipi-dbi/1cbd40135a8c7f25d7b444a7fac77fd3c3ad471e/mipi-dbi-cmd /usr/src/mipi-dbi-cmd
COPY firmware/blikvm,v4-lcd.txt /usr/src/blikvm,v4-lcd.txt
RUN python3 /usr/src/mipi-dbi-cmd extra-firmware/blikvm,v4-lcd.bin /usr/src/blikvm,v4-lcd.txt
COPY --from=wireless-regdb-src /usr/src/wireless-regdb/regulatory.db /usr/src/wireless-regdb/regulatory.db.p7s extra-firmware/
COPY kernel.config .config
RUN make olddefconfig

RUN export KBUILD_BUILD_TIMESTAMP=$(cat .kernel-version) \
    && make -j$(nproc) Image dtbs modules \
    && mkdir -p /out/headers \
    && make -j$(nproc) INSTALL_HDR_PATH=/out/headers headers_install \
    && make -j$(nproc) INSTALL_MOD_PATH=/out/modules modules_install \
    && rm -f /out/modules/lib/modules/*/build \
    && cp arch/arm64/boot/Image /out/Image \
    && cp .config /out/config \
    && cp arch/arm64/boot/dts/allwinner/sun50i-h616-mangopi-mcore.dtb /out/sun50i-h616-mangopi-mcore.dtb

FROM alpine@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

COPY --from=build /out /built

ENTRYPOINT [ "sh", "-c", "exec cp -r -v /built/* /out" ]
