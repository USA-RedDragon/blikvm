FROM alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

RUN apk add --no-cache \
    tar \
    squashfs-tools \
    dosfstools \
    mtools \
    sfdisk \
    u-boot-tools \
    zstd \
    coreutils

COPY assemble.sh /usr/local/bin/assemble

ENTRYPOINT [ "/usr/local/bin/assemble" ]
