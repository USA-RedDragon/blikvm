# BliKVM V4 from Scratch

## Introduction

This project is an experiment to build the complete software stack from U-Boot to KVMD on the Allwinner BliKVM V4 box. The goal is to minimize the OS size and security attack surface, and to provide a constantly up-to-date environment.

## TODOs

- Ethernet: the internal 100M PHY (AC300) on emac1 is not initialized, so emac1 fails with "EMAC reset timeout"
- Replace the Armbian rootfs (pack KVMD into initramfs and boot using an overlayfs rootfs)
- Test wifi
- Test GPIOs
  - fan (`GPIOI13(269)`)
  - buzzer (`GPIOI15(271)`)
  - ATX control
- Minify kernel
