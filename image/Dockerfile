FROM alpine:3.24.4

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
