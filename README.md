# BliKVM V4 from Scratch

## Introduction

This project is an experiment to build the complete software stack from U-Boot to KVMD on the Allwinner BliKVM V4 box. The goal is to minimize the OS size and security attack surface, and to provide a constantly up-to-date environment.

`blikvmd/` holds blikvmd, our own KVM-over-IP daemon that replaces the vendor application. See [blikvmd/README.md](blikvmd/README.md).

`rootfs/` and `image/` build the read-only Alpine root filesystem and the A/B card image. See [rootfs/README.md](rootfs/README.md).

## TODOs

- H.264 video in the web UI (hardware encoder on the H616 video engine)
- Raise the capture card's JPEG quality to what the link allows
- Minify kernel
