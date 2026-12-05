FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS toolchain

RUN apk add --no-cache clang lld llvm make pkgconf

# The arm64 C library and libgcc that blikvmd links statically, installed
# by the build machine's apk without running arm64 code.
RUN apk add --no-cache --root /sysroot --arch aarch64 --initdb --no-scripts \
        --keys-dir /usr/share/apk/keys/aarch64 --repositories-file /etc/apk/repositories \
        musl-dev gcc \
    && ls /sysroot/usr/lib/gcc/aarch64-alpine-linux-musl

ENV TARGET_CC="clang --target=aarch64-alpine-linux-musl --sysroot=/sysroot" TARGET_LDFLAGS="-fuse-ld=lld"

# libopus for the Opus audio encoder, built for the H616 (Cortex-A53) with
# its NEON code.
FROM toolchain AS libopus

ARG OPUS_VERSION=1.6.1
ADD --checksum=sha256:6ffcb593207be92584df15b32466ed64bbec99109f007c82205f0194572411a1 \
    https://downloads.xiph.org/releases/opus/opus-${OPUS_VERSION}.tar.gz /usr/src/opus.tar.gz

WORKDIR /usr/src/opus
RUN tar -xzf ../opus.tar.gz --strip-components=1 \
    && ./configure --host=aarch64-alpine-linux-musl --prefix=/opt/opus \
        --enable-static --disable-shared --disable-doc --disable-extra-programs \
        CC="$TARGET_CC" LDFLAGS="$TARGET_LDFLAGS" AR=llvm-ar RANLIB=llvm-ranlib CFLAGS="-O2 -mcpu=cortex-a53" \
        > configure.log \
    && grep -iE 'intrinsics|run-time cpu|floating point' configure.log \
    && make -j"$(nproc)" install

# alsa-lib for the audio capture, with the PCM and control interfaces only.
# blikvmd opens the hw plugin directly, so it needs no configuration files,
# no plugins loaded by name and no libdl.
FROM toolchain AS alsalib

RUN apk add --no-cache --root /sysroot --arch aarch64 --no-scripts \
        --keys-dir /usr/share/apk/keys/aarch64 --repositories-file /etc/apk/repositories \
        linux-headers

ARG ALSA_VERSION=1.2.16.1
ADD --checksum=sha256:f740db7f488255944ffd4428416ee3390a96742856916433df468c281436480e \
    https://www.alsa-project.org/files/pub/lib/alsa-lib-${ALSA_VERSION}.tar.bz2 /usr/src/alsa-lib.tar.bz2

WORKDIR /usr/src/alsa-lib
RUN tar -xjf ../alsa-lib.tar.bz2 --strip-components=1 \
    && ./configure --host=aarch64-alpine-linux-musl --prefix=/opt/alsa --with-configdir=/usr/share/alsa \
        --enable-static --disable-shared --disable-rawmidi --disable-hwdep --disable-seq \
        --disable-ucm --disable-topology --disable-aload --disable-old-symbols --disable-python \
        --without-libdl --with-pcm-plugins=null --with-ctl-plugins=none \
        CC="$TARGET_CC" LDFLAGS="$TARGET_LDFLAGS" AR=llvm-ar RANLIB=llvm-ranlib CFLAGS="-O2 -mcpu=cortex-a53" \
        > configure.log \
    && make -j"$(nproc)" install \
    && if llvm-nm -u /opt/alsa/lib/libasound.a | grep -qw dlopen; then echo "libasound.a uses dlopen" >&2; exit 1; fi

FROM toolchain AS build

COPY --from=libopus /opt/opus /opt/opus
COPY --from=alsalib /opt/alsa /opt/alsa

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

# cgo is only for libopus and alsa-lib; netgo and osusergo keep the resolver and the
# user lookup in Go, as in a CGO_ENABLED=0 build.
ARG VERSION=dev
ARG COMMIT=none
RUN CGO_ENABLED=1 GOOS=linux GOARCH=arm64 CC="$TARGET_CC" CGO_LDFLAGS="$TARGET_LDFLAGS" \
    PKG_CONFIG_LIBDIR=/opt/opus/lib/pkgconfig:/opt/alsa/lib/pkgconfig \
    go build -trimpath -tags netgo,osusergo \
    -ldflags "-s -w -buildid= -X main.version=${VERSION} -X main.commit=${COMMIT} -linkmode external -extldflags -static" \
    -o /out/blikvmd . \
    && go version -m /out/blikvmd | head -n 3 \
    && if llvm-readelf -l /out/blikvmd | grep -q INTERP; then echo "blikvmd is not static" >&2; exit 1; fi

FROM scratch AS rootfs

COPY --from=build /out/blikvmd /usr/sbin/blikvmd

FROM alpine@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

COPY --from=build /out/blikvmd /built/blikvmd

ENTRYPOINT [ "sh", "-c", "exec cp -v /built/blikvmd /out/" ]
