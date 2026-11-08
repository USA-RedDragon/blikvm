setenv bootargs "console=ttyS0,115200 root=/dev/mmcblk0p1 rootfstype=ext4 rootwait cfg80211.ieee80211_regdom=US usb-storage.quirks=0x2537:0x1066:u,0x2537:0x1068:u"

load ${devtype} ${devnum}:${distro_bootpart} ${kernel_addr_r} ${prefix}Image
load ${devtype} ${devnum}:${distro_bootpart} ${fdt_addr_r} ${prefix}sun50i-h616-mangopi-mcore.dtb
booti ${kernel_addr_r} - ${fdt_addr_r}
