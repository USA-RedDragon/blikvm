# BliKVM root filesystem and SD card image

This directory builds a minimal Alpine Linux root filesystem for the BliKVM v4 (MangoPi MCore, Allwinner H616). The root filesystem is read-only at runtime. The SD card has two root slots (A and B) for safe updates and a persistent data partition.

## SD card layout

The card uses an MBR (DOS) partition table. GPT is not used because the GPT partition entries (bytes 1 KiB to 17 KiB) overlap the U-Boot SPL, which the H616 boot ROM reads from 8 KiB.

| Offset | Size | Contents |
| --- | --- | --- |
| 8 KiB | about 720 KiB | U-Boot SPL, TF-A and U-Boot (`u-boot-sunxi-with-spl.bin`) |
| 4 MiB | 256 MiB | p1, FAT32, bootable flag, label `BLIKVM-BOOT` |
| 260 MiB | 512 MiB | p2, root slot A, squashfs |
| 772 MiB | 512 MiB | p3, root slot B, squashfs |
| 1284 MiB | rest of the card | p4, data, ext4, label `blikvm-data`, mounted at `/data` |

The boot partition holds:

```
/boot.scr        A/B boot script (compiled from u-boot/boot.cmd)
/boot.cmd        source of boot.scr
/ab.env          A/B state: BOOT_ORDER, BOOT_A_LEFT, BOOT_B_LEFT
/A/Image         kernel for slot A
/A/board.dtb     device tree for slot A
/B/Image         kernel for slot B
/B/board.dtb     device tree for slot B
/uboot.env       only if someone runs saveenv by hand; the boot flow does not use it
```

Each slot has its own kernel and device tree, so an update changes the kernel and the root filesystem together. The kernel modules metadata in `/lib/modules/<version>` is inside the slot's root filesystem and always matches that slot's kernel.

The image builder writes the same build into slot A and slot B, and leaves p4 as a 16 MiB placeholder. On first boot the system grows p4 to the end of the card and formats it (see "First boot").

## Build

`build.sh` at the top of the repository builds everything: kernel, U-Boot, then `image/build.sh out`. To build only the root filesystem and the card image from existing kernel and U-Boot outputs:

```
BUILDX_BUILDER=<builder with linux/arm64> image/build.sh out
```

`image/build.sh` does this:

1. If `blikvmd/Dockerfile` exists, builds it for linux/arm64 and takes `usr/sbin/blikvmd` from its `rootfs` stage, built with `VERSION` set to the build ID (`git describe --always --dirty`) and `COMMIT` to the short commit hash. If it does not exist, the image is built without the daemon.
2. Builds `rootfs/Dockerfile` for linux/arm64 and loads it as the `blikvm-rootfs` image.
3. Runs `docker create` and `docker export` to get `out/rootfs.tar`.
4. Runs the `blikvm-rootfs-image` tools container (`image/Dockerfile`, `image/assemble.sh`). It runs as root inside the container only; it needs no root on the host and no loop devices.

The tools container fixes what `docker export` leaves wrong, then builds the images:

- removes `/.dockerenv` and the placeholder `/dev/console`, `/dev/pts` and `/dev/shm` (the kernel mounts devtmpfs on `/dev`);
- replaces the empty `/etc/hostname` and `/etc/hosts` placeholders, and makes `/etc/resolv.conf` a link to `/run/resolv.conf`;
- checks that `/etc/inittab` is ours;
- adds the kernel's `out/modules/lib/modules` tree and writes `/etc/blikvm-release` (build ID and date);
- builds `out/update/root.sqfs` with mksquashfs (zstd level 19, 256 KiB blocks, timestamps clamped to `SOURCE_DATE_EPOCH`), and `out/update.tar` with the four update files for the web UI;
- builds the FAT boot partition with mtools, compiles `boot.scr` with mkimage, partitions the card image with sfdisk and writes all parts with dd.

The image has no SSH keys and no passwords. See "First boot" for how to get in.

Arm64 emulation: `rootfs/Dockerfile` has `RUN` steps for linux/arm64. With a `docker-container` buildx builder this works without host configuration, because BuildKit uses its bundled QEMU. With the default `docker` driver the host needs binfmt_misc registered with the F (fix binary) flag.

Outputs in `out/`:

| File | Use |
| --- | --- |
| `sdcard.img` | full card image (sparse file); write it with `dd` |
| `sdcard.img.zst` | the same image, zstd compressed |
| `update/root.sqfs`, `update/Image`, `update/board.dtb`, `update/SHA256SUMS` | update bundle for `blikvm-slot install` |
| `update.tar` | the same four files as one tar, for Settings > Software update in the web UI |
| `rootfs.tar` | the `docker export` output |
| `boot.scr`, `boot.cmd` | A/B boot script |

Set `DISK_ID` (8 hex digits) to fix the MBR disk ID. Otherwise each build gets a random one. The kernel finds the root slot by `PARTUUID=<disk id>-02` or `-03`, so two cards with the same disk ID in one machine would be ambiguous.

## Filesystem choice

The root slots use squashfs with zstd compression.

- The root must be read-only, so a writable filesystem such as ext4 gives no benefit and adds a journal and fsck to a partition that is never written.
- squashfs with zstd is supported by our kernel (`CONFIG_SQUASHFS=y`, `CONFIG_SQUASHFS_ZSTD=y`). EROFS would also work and reads faster on random access, but `CONFIG_EROFS_FS` is not set in `kernel/kernel.config`, so it would need a kernel change.
- The root is about 25 MiB of files and 7.4 MiB as squashfs (measured). Small slots write fast during updates, and the update bundle is small.
- A slot image is one file that is written with `dd` and verified with sha256sum. There is no filesystem to create on the device.

The data partition is ext4 because it must be writable and must survive power loss (journal), and `e2fsck` can repair it at boot.

## Packages

The base is `alpine:3.24.4` (latest stable release). It provides musl, busybox (shell, core tools, `init`, `getty`, `login`, `udhcpc`, `syslogd`, `klogd`, `ntpd`), alpine-baselayout and alpine-release. Added packages:

| Package | Why |
| --- | --- |
| `openrc` | init system and service manager |
| `busybox-openrc` | OpenRC services for busybox `syslogd`, `klogd` and `ntpd` |
| `openssh-server`, `openssh-server-common-openrc` | `sshd` and its OpenRC service |
| `openssh-keygen` | creates the SSH host key on first boot |
| `sudo` | privilege escalation for the admin user |
| `ifupdown-ng` | `networking` service; runs busybox `udhcpc` for DHCP |
| `e2fsprogs` | `mke2fs` on first boot and `e2fsck` at every boot for `/data` |
| `sfdisk`, `partx` | grow the data partition on first boot while the root partition is in use |
| `wpa_supplicant` | optional Wi-Fi; it runs only when Wi-Fi is set up |
| `iw` | sets the Wi-Fi regulatory region from the settings |
| `linux-pam` | only for `unix_chkpwd`, the standard password checker; no PAM stack is configured (Alpine's sshd, sudo and login do not use PAM) |

`apk-tools` is removed: packages cannot be installed on a read-only root, and updates replace the whole slot. The package database stays in `/lib/apk/db/installed`, so the image can still be scanned for vulnerable versions. Package versions are not pinned individually, because Alpine removes old package versions from its mirrors; the release tag pins the branch.

Not installed: a CA certificate bundle (nothing on the system makes TLS client connections; add `ca-certificates-bundle` if blikvmd needs it), cron, mdev or udev (devtmpfs creates the device nodes, all firmware is built into the kernel and there are no loadable modules), kmod (busybox `modprobe` reads the built-in module list), chrony (busybox `ntpd` is enough for a client), nftables (see "Security model").

## What runs

| Runlevel | Services |
| --- | --- |
| sysinit | `sysfs`, `devfs`, `dmesg`, `blikvm-link` |
| boot | `blikvm-clock`, `hostname`, `sysctl`, `localmount` (with `fsck` and `root` as dependencies), `syslog`, `klogd`, `networking`, `blikvm-data`, `blikvm-system`, `blikvm-hostkeys` |
| default | `sshd`, `ntpd`, `blikvm-reboot`, `blikvm-helper`, `blikvmd-prepare`, `blikvmd`, `blikvmd-gadget`, `blikvm-wifi`, `blikvm-boot-ok` |
| shutdown | `killprocs`, `mount-ro` |

Our services:

- `blikvm-link` (sysinit) sets the `eth0` link up, without an address, as soon as OpenRC starts. The Ethernet PHY (the AC300 EPHY on EMAC1) needs about 2 seconds to negotiate 100 Mbit/s after the link goes up; this way that time overlaps the rest of the boot instead of starting when `networking` runs, and the DHCP client finds carrier at once. `networking` (boot runlevel, which starts only after sysinit is done) then only adds the address; `ip link set up` on a link that is up changes nothing.
- `blikvm-clock` sets the clock to the image build time if the clock is older (the board has no RTC battery). `blikvm-data` then moves it forward to the time of the last clean shutdown, and `ntpd` sets the real time.
- `blikvm-data` finds partition 4 on the disk that holds the root slot, formats it on first boot, runs `e2fsck -p`, and mounts it on `/data` with `nosuid,nodev,noexec,noatime`. If `e2fsck` cannot repair it, it mounts `/data` read-only so that the system still boots.
- `blikvm-system` (root, before `networking` and `sshd`) runs `blikvmd system boot`, which applies the saved settings (see "Settings"), then imports SSH keys from the boot partition (see "First boot").
- `blikvm-hostkeys` keeps the SSH host key in `/data/ssh/hostkeys` and links `/run/ssh` to it. If `/data` is not writable and has no key, it creates a temporary key in `/run` so that SSH still works for recovery.
- `blikvmd-prepare` (root, runs once before blikvmd) gives the `blikvmd` user what the daemon needs: it sets busybox `mdev` as the kernel hotplug helper (`/etc/mdev.conf` gives `/dev/hidg*`, `/dev/video*` and the ALSA capture and control nodes `/dev/snd/pcmC*D*c` and `/dev/snd/controlC*` to group `blikvmd`, mode 0660, also when the gadget binds later or the capture device reconnects), gives `/dev/video*`, `/dev/fb0`, `/dev/gpiochip*`, the ALSA capture and control nodes and the `gpio-keys` input device to group `blikvmd`, gives the backlight `brightness` and `bl_power` attributes to `blikvmd`, and makes `/data/blikvmd` and everything in it `blikvmd:blikvmd` with mode 0700. It only changes owners and modes, so it is quick.
- `blikvmd-gadget` (root, runs once after blikvmd) runs `blikvmd gadget-up --owner blikvmd`, which creates and binds the USB gadget as root and gives the daemon the `/dev/hidg*` nodes, the mass storage `file`, `cdrom`, `ro` and `forced_eject` attributes, and the UDC `srp` attribute that signals USB remote wakeup. It runs after blikvmd so that the web UI does not wait for it: blikvmd listens first and attaches to the gadget when it is bound and handed over (it tries again for up to 20 seconds, and the web UI shows USB as starting until then). Its stop runs `blikvmd gadget-down` only while blikvmd is stopped (the helper stops blikvmd before it restarts this service for a USB settings change); at shutdown, where it stops before blikvmd, it leaves the gadget in place. The gadget therefore stays bound while blikvmd restarts.
- `blikvm-reboot` (root) is the only way blikvmd can reboot the box (front button hold). `/usr/libexec/blikvm/reboot-helper` makes the FIFO `/run/blikvm/reboot` (owner `root:blikvmd`, mode 0620, so only root and the `blikvmd` group can write), reads at most 7 bytes per request, runs `/sbin/reboot` (a clean OpenRC shutdown) only for the exact text `reboot`, logs every request, and waits 2 seconds after an invalid one. A FIFO is used instead of a Unix socket because busybox has no socket server, file permissions give the same access control, and the helper is a dozen lines of shell that never parses its input. A sudo rule would not work: the daemon runs with `no_new_privs`, which blocks sudo.
- `blikvm-helper` (root, under `supervise-daemon`) runs `blikvmd helper`, the only way blikvmd changes the system. See "Settings".
- `blikvmd` runs `/usr/sbin/blikvmd` under `supervise-daemon` (restart on crash) through `/usr/libexec/blikvm/blikvmd-run`, which runs `blikvmd atx-release` (with the same `--config`) and then replaces itself with the daemon. Every start and every respawn after a crash thus drives the ATX button lines low first, so a crash during a press releases the button about 2 seconds later (the respawn delay) instead of when the new daemon reaches its ATX setup. `start_pre` would not do this, because `supervise-daemon` does not run it for a respawn. The daemon runs as user and group `blikvmd` (a system account with no login and no home), with `no_new_privs` and only `CAP_NET_BIND_SERVICE` (for ports 80 and 443) as its permitted, effective and ambient capability. Its stdout and stderr both go to syslog as `daemon.info`, because blikvmd writes every message to stderr and puts the real level (`INF`, `WRN`, `ERR`) in the line itself, as plain text without color codes (the init scripts set `NO_COLOR=1`). If the binary is not installed, the service prints "not installed, skipping" and does nothing. Arguments go in `blikvmd_args` in `/etc/conf.d/blikvmd`.
- `blikvm-wifi` starts `wpa_supplicant` and DHCP on `wlan0` only if Wi-Fi is set up: it uses `/run/blikvm/wpa_supplicant.conf` (rendered from the settings) or, if that does not exist, a hand-written `/data/wifi/wpa_supplicant.conf`. Wi-Fi is off by default.
- `blikvm-boot-ok` runs last. See "Updates".
- Shutdown: `/sbin/reboot`, `/sbin/poweroff` and `/sbin/halt` are links to `/usr/libexec/blikvm/shutdown-request`, which writes the first request to `/run/blikvm-shutdown` (busybox init also acts only on the first one) and then runs the busybox command. The record is removed if that command fails or is interrupted. After `openrc shutdown` has stopped the services, killed the remaining processes and unmounted or remounted the filesystems read-only, the last `::shutdown` action in `/etc/inittab` (`/usr/libexec/blikvm/shutdown-final`) runs `reboot -f`, `poweroff -f` or `halt -f`. This skips the two fixed 1 second pauses of busybox init (after its last SIGTERM to all processes, and before the reboot call). If no request was written (for example `kill -TERM 1`), or an ext4 or FAT filesystem is still mounted read-write, busybox init does its normal shutdown.

OpenRC rebuilds its dependency cache at every boot, because the cache is in `/run`. To make that faster, the image removes the Alpine services that no runlevel uses (`binfmt`, `bootmisc`, `cgroups`, `crond`, `hwclock`, `local`, `modules`, `netmount`, `seedrng`, `swap`, `wpa_supplicant` and others, see `rootfs/Dockerfile`).

The serial console runs `getty` on the console given by `console=` on the kernel command line (`ttyS0` at 115200 on the board). It asks for the user name and password (busybox `login`, the admin password from the web UI). `/etc/inittab` starts the default runlevel with `once`, not `wait`, so the console login starts at the same time and is there even if a service hangs.

`/etc/e2fsck.conf` sets `broken_system_clock`, because `e2fsck` runs before NTP and the board has no RTC battery.

Networking: `eth0` (and `wlan0` when Wi-Fi is on) uses DHCP through busybox `udhcpc`, started by our ifupdown-ng executor `/usr/libexec/ifupdown-ng/blikvm-dhcp`. It sends the hostname `blikvm` (option 12) and the MAC as client identifier (option 61, the busybox default). A `udhcpc` hook saves each leased address in `/data/dhcp/<iface>.ip`, and at the next boot `udhcpc -r` asks for that address again (option 50). Unlike the stock ifupdown-ng `dhcp` executor, it does not run `udhcpc -R`, so no DHCPRELEASE is sent at shutdown and the server does not free the address. Before this, every reboot released the lease and asked for no address, so a router could hand out a different one. `networking` starts after `blikvm-data` so that `/data` is mounted. The executor starts `udhcpc` in the background and returns at once, so the boot does not wait for a lease: `sshd` and blikvmd listen on all addresses and do not need one. It starts `udhcpc` when the link has carrier, or after 10 seconds without carrier, because discover packets sent before the link is up are lost and `udhcpc` then waits 3 seconds for its next try. `udhcpc` logs to syslog (`-S`). The ifupdown-ng hook `/etc/network/if-up.d/dad`, which makes `ifup` wait until IPv6 duplicate address detection is done (about 1 second after the link comes up), is removed, because nothing binds to a specific IPv6 address. Without an answer it keeps trying with the busybox retry timing (on this image, 5 discovers 3 seconds apart, then a 20 second pause). IPv6 uses SLAAC from the kernel. DNS servers from DHCP go to `/run/resolv.conf`. NTP uses `pool.ntp.org` through busybox `ntpd` in client mode. Because `ntpd` can now start before the lease, when it cannot resolve its servers yet and would retry only after 4, 12, 28 seconds and so on, the `udhcpc` hook `/etc/udhcpc/post-bound/ntpd` restarts it when a lease is bound. The host name, a static address, DNS and NTP servers can be changed in the web UI (see "Settings").

## Read-only root and writable paths

| Path | Type | Notes |
| --- | --- | --- |
| `/` | squashfs, read-only | the active slot |
| `/run` | tmpfs (mounted by OpenRC) | PID files, OpenRC state, `resolv.conf`, `/run/ssh` link |
| `/tmp` (`/var/tmp` links here) | tmpfs, 64 MiB, `noexec` | |
| `/var/log` | tmpfs, 16 MiB, `noexec` | syslog is a 1 MiB ring buffer in RAM; read it with `logread` |
| `/data` | ext4 on p4 | persistent state |
| `/var/lib/blikvmd` | link to `/data/blikvmd` | daemon state |

Persistent layout on `/data`:

```
/data/ssh/hostkeys/ssh_host_ed25519_key[.pub]   SSH host key (created on first boot), directory 0700
/data/ssh/authorized_keys/<user>                the authorized SSH keys, root-owned, readable (Settings > SSH keys)
/data/blikvmd/                         blikvmd state (/var/lib/blikvmd)
/data/blikvmd/images/                  virtual-media images
/data/wifi/wpa_supplicant.conf         optional hand-written Wi-Fi config, used when Wi-Fi is not set up in the web UI
/data/wifi/wpa_supplicant.conf.tmpl    optional replacement for the Wi-Fi template (root-owned, not group or world writable)
/data/system/settings.yaml             settings from the web UI, root:blikvmd 0640
/data/system/secrets.yaml              the Wi-Fi passphrase, root 0600
/data/system/shadow                    /etc/shadow (a link to this file), root:shadow 0640
/data/system/network-pending.yaml      only while a network change waits for confirmation
/data/system/blikvmd-override.yaml     optional, for development and tests only: blikvmd configuration keys (see the blikvmd README)
/data/system/update/                   an update being installed from the web UI, root 0700
/data/.factory-reset                   only between a factory reset request and the next boot
/data/dhcp/<iface>.ip                  last DHCP address, requested again at boot
/data/update/                          a good place to upload an update bundle
/data/.clock                           time of the last clean shutdown
```

The admin home directory `/home/admin` is on the read-only root. Shell history is not saved.

## First boot

1. U-Boot runs `boot.scr`, which boots slot A.
2. `blikvm-data` sees the `BLIKVM-DATA-UNFORMATTED` marker that the image builder writes at the start of p4. Only then it grows p4 to the end of the card (`sfdisk -N 4`, then `partx -u` because the root partition is in use) and creates the ext4 filesystem. Without the marker it never formats anything, so a damaged filesystem is not erased.
3. `blikvm-system` creates `/data/system/shadow` from the image's `/etc/shadow.image`: root is locked and admin has no password yet.
4. `blikvm-hostkeys` creates the ed25519 host key in `/data/ssh/hostkeys`.
5. `blikvm-boot-ok` confirms slot A.

The image has no SSH keys and no password. To get in:

- Web UI: open the address on the front screen and enter the setup code shown there, then choose the admin password. This one password is used by the web UI, the serial console and sudo.
- SSH: put an `authorized_keys` file (or `authorized_keys.txt`) with your public keys in the root of the FAT boot partition before the first boot, or at any time later. At every boot `blikvm-system` checks for it, adds each valid key (options such as `command=` are refused, RSA needs 2048 bits) to `/data/ssh/authorized_keys/admin`, and renames the file to `authorized_keys.imported` so it is read only once. Keys can then be listed, added and removed in Settings > Security.

The host key stays on `/data`, so it survives reboots and slot updates. It changes only if the card is written again with `sdcard.img`.

## Security model

- Only `sshd` (TCP 22) and blikvmd listen on the network. `udhcpc` uses a raw socket and `ntpd` runs as a client only (no `-l`).
- SSH: key only by default (`AuthenticationMethods publickey`, no password or keyboard-interactive), `AllowUsers admin`, `PermitRootLogin no`, no agent, X11 or tunnel forwarding, local TCP forwarding allowed (to reach a web UI through SSH). Authorized keys are in `/data/ssh/authorized_keys/admin` (root-owned, managed by the helper). When Settings changes the keys, lines that the helper cannot use (for example a key with options such as `from=` added by hand) stay in the file as comments that start with `# blikvmd cannot use this line:`, so they are not lost and do not grant access. sshd's own limits slow down guessing: `MaxAuthTries 3`, `LoginGraceTime 30`, `MaxStartups 10:30:60`, `PerSourceMaxStartups 4` and `PerSourcePenalties`. In Settings, SSH can be switched to "keys or password" (sshd then checks the admin password in `/etc/shadow`), or off: sshd then listens on 127.0.0.1 and ::1 only, so port 22 is closed on the network while the A/B health check still sees sshd running.
- Accounts: root is locked (`!` in `/etc/shadow`). `admin` has no password (`*`) until it is set on the web setup page. The password is a busybox `cryptpw -m sha512` hash (`$6$`, 5000 rounds, the Alpine default), which is weaker against offline guessing than the argon2id that blikvmd used before; that is the price of using the system's own tools. `/etc/shadow` is a link to `/data/system/shadow` so that the password survives updates; at every boot `blikvm-system` adds any account that a newer image has in `/etc/passwd` but the saved file lacks, from `/etc/shadow.image`.
- sudo: `admin ALL=(ALL:ALL) ALL` in `/etc/sudoers.d/admin`, so sudo asks for the admin password. While the password is still locked (before setup), `blikvm-system` writes `/run/blikvm/sudoers.d/nopasswd` (included from `/etc/sudoers.d/admin`) so the box stays manageable over SSH and serial; the helper removes it when the password is set. If `/run` is empty for any reason, sudo asks for the password. If the password is set with `sudo passwd admin` before setup, the passwordless rule stays until the next reboot.
- The root filesystem is read-only and is replaced as a whole on update. `/tmp`, `/var/log` and `/data` are `noexec`.
- Sysctls in `/etc/sysctl.d/90-blikvm.conf`: `kptr_restrict=2`, `dmesg_restrict=1`, `yama.ptrace_scope=2`, unprivileged BPF off, BPF JIT hardening, `sysrq=0`, `protected_fifos` and `protected_regular`, no core dumps of setuid programs, no line discipline autoload, user namespaces off, no ICMP redirects or source routing, strict reverse path filter, SYN cookies.
- No firewall. The kernel has no nftables (`# CONFIG_NF_TABLES is not set`) and the legacy iptables back end is also off (`# CONFIG_NETFILTER_XTABLES_LEGACY is not set`), so no packet filter can be loaded. Because only sshd and blikvmd listen, a firewall would be defense in depth only. To add one, enable these kernel options and add the `nftables` package with a ruleset in `/etc/nftables.d`:

  ```
  CONFIG_NF_TABLES=y
  CONFIG_NF_TABLES_INET=y
  CONFIG_NFT_CT=y
  CONFIG_NFT_REJECT=y
  CONFIG_NFT_REJECT_INET=y
  CONFIG_NFT_LIMIT=y
  CONFIG_NFT_LOG=y
  CONFIG_NF_LOG_SYSLOG=y
  ```

  `CONFIG_NF_CONNTRACK=y` is already set. `NFT_REJECT_INET` selects `NF_REJECT_IPV4` and `NF_REJECT_IPV6`.
- Updates are verified only with SHA256SUMS, which protects against corrupted transfers but not against a malicious bundle. Anyone who can run `blikvm-slot install` is already root, and anyone who knows the admin password can install a bundle from the web UI.
- Physical access gives full access: the card is not encrypted. The serial console asks for the admin password, but anyone who can remove the card can change it.

## Settings

The web UI (Settings) changes system settings through a root helper. blikvmd itself stays unprivileged.

- `blikvm-helper` runs `blikvmd helper` as root. It listens on `/run/blikvm/helper.sock` (root:blikvmd 0660) and also checks the peer with `SO_PEERCRED`: only the `blikvmd` user and root may connect. Each connection carries one JSON request of at most 64 KiB with an op from a fixed list and strictly decoded arguments; ops that change something run one at a time. The helper validates every value again (host names per RFC 1123, IPv4 addresses and prefixes, DNS and NTP servers, the region from a fixed list of ISO 3166 codes, SSIDs and WPA passphrases, real SSH public keys) and runs only fixed programs with fixed arguments: `ifup`/`ifdown`, `ip addr flush`, `rc-service` for a fixed list of services, `iw reg set`, `unix_chkpwd`, `cryptpw`, `blikvm-slot install`, `reboot`, `poweroff`. It never starts a shell with user input.
- Passwords: the helper checks the admin password with `unix_chkpwd admin nonull` (from linux-pam) and hashes a new one with busybox `cryptpw -m sha512`; it only writes that hash into the shadow file (busybox `chpasswd` cannot be used, because it also rewrites `/etc/passwd` on the read-only root). It never hashes or compares a password itself. Wrong passwords are limited for all callers together with a token bucket: 5 at once, then one every 12 s; while the bucket is empty a check is refused at once with the time to wait, and blikvmd answers it as too many attempts. This never locks the account, but someone who keeps guessing faster than one guess every 12 s delays the owner's logins too (existing sessions keep working). Passwords are 8 to 256 bytes (unix_chkpwd reads at most 512). blikvmd adds its per-IP login limits. The password, SSH keys, SSH mode, the TLS certificate, updates and the factory reset need the current password, which the helper checks itself.
- At boot `blikvm-system` first converts the JSON files of earlier builds (`settings.json`, `secrets.json`, `network-pending.json`) to YAML: it validates each one, writes the YAML file atomically with the same owner and mode, and removes the JSON file. A JSON file that does not decode stays in place and is logged; a JSON file next to an existing YAML file is removed. Then it writes the runtime files from `settings.yaml`, which the stock services read through small hooks: `/run/blikvm/interfaces` (`/etc/conf.d/networking` and `blikvm-wifi` use it, and fall back to `/etc/network/interfaces`), `/run/blikvm/udhcpc.conf` (`RESOLV_CONF=no` when DNS servers are set; `/run/resolv.conf` then comes from the settings), `/run/blikvm/ntpd.conf` (`NTPD_OPTS`), `/run/blikvm/sshd.conf` (`command_args`), `/run/blikvm/wpa_supplicant.conf` and `/run/blikvm/sudoers.d/nopasswd`. It sets the host name and runs `iw reg set`. A missing or broken settings file gives the defaults. Unknown keys are errors, logged with the key, line and column.
- Wi-Fi: `wpa_supplicant.conf` is rendered from the Go text/template `/etc/blikvm/wpa_supplicant.conf.tmpl`, or from `/data/wifi/wpa_supplicant.conf.tmpl` if that exists, is owned by root and is not group or world writable. The SSID is always written as hex digits, WPA2 gets the PBKDF2 key as 64 hex digits, and WPA3 (SAE) gets the passphrase in quotes, which is safe because passphrases are 8 to 63 printable ASCII characters. The template gets `.SSIDHex`, `.Security`, `.Hidden`, `.PSKHex`, `.PassphraseQuoted` and `.Country`.
- Region: `iw reg set <code>` at boot and when it changes, and `country=` in the Wi-Fi config. With no region set, the box uses the world domain `00`: the kernel's own default, also applied with `iw reg set 00` at boot for cards whose older boot script still passes a country.
- Network changes (host name, DHCP or static address, DNS, NTP) use confirm-or-revert. The helper saves the old settings in `network-pending.yaml` with a deadline (30 to 300 s, 60 by default), answers, then applies the change. Only a request on a connection that the browser opened after the change, to an IPv4 address that eth0 has now, can keep it, which shows that the new wired settings work (loopback through an SSH tunnel, Wi-Fi and IPv6 do not count). Without that, the helper goes back to the old settings at the deadline, after a helper restart, or at the next boot.
- Device settings (front screen timeout, brightness and start state, relative mouse, USB vendor and product ID, ATX, paste layout, remote wakeup, HDMI audio on or off and its bit rate) and Advanced settings (audio encoder effort, H.264 latency guard, capture rate, HTTPS and HTTP ports, WebRTC UDP port) override the defaults built into blikvmd. There is no blikvmd configuration file in the image. The helper restarts blikvmd, and for USB changes also `blikvmd-prepare`, which builds the gadget again.
- Factory reset: the helper creates `/data/.factory-reset` (synced) and reboots. `blikvm-data` sees it after mounting `/data`, unmounts it, writes the unformatted marker to p4 and formats it as on the first boot. A power loss at any step either formats at the next boot or leaves everything as it was. Everything on `/data` goes, including the SSH host key, the clock floor and the DHCP lease. The boot partition and both slots stay as they are.

## A/B boot

U-Boot runs distro boot, finds `/boot.scr` on the bootable FAT partition, and runs it. The script (`u-boot/boot.cmd`) follows the vendor 3.0 and RAUC scheme with the same variable names:

1. Load `/ab.env` and import only `BOOT_ORDER`, `BOOT_A_LEFT` and `BOOT_B_LEFT`. Missing or invalid values get the defaults `A B`, 3 and 3.
2. Take the first slot in `BOOT_ORDER` that has attempts left, and decrement its counter.
3. Write the three variables back to `/ab.env` (`env export -t` and `save`, a FAT write).
4. Load `/<slot>/Image` at `kernel_addr_r` rounded up to 2 MiB (`0x40200000` on the board, `0x40400000` in QEMU). An arm64 `Image` with `text_offset` 0 and flag bit 3 set (ours) runs at a 2 MiB boundary, and `booti` copies it there if it is anywhere else (the "Moving Image" step, about 0.16 s on the board), so loading it there skips the copy. An LZ4 kernel was tried and dropped: U-Boot's `unlz4` on the board took 0.66 s for the 25.7 MB kernel, so reading 13.8 MB and unpacking (1.29 s from the script to "Starting kernel") was slower than reading the uncompressed `Image` (1.13 s).
5. Boot it with `/<slot>/board.dtb` and `root=PARTUUID=<disk id>-0<2|3> rootfstype=squashfs ro rootwait=15 panic=10 blikvm.slot=<slot>`. If `/<slot>/initrd` exists, it is passed too, and if the U-Boot variable `ab_fdt` is set, the device tree at that address is used instead of `board.dtb`. Only the QEMU test uses these two (see "Testing in QEMU"). The script also sets `ab_console` to `ttyS0,115200` unless it is already set.
6. If `save` fails (for example a write-protected card), add `blikvm.nocount`: the attempt is not counted, so `blikvm-boot-ok` will not reboot on a failed health check.
7. If no slot has attempts left, print `A/B: no bootable slot` and boot the first slot in `BOOT_ORDER` without counting, with `blikvm.lastresort` on the command line. This keeps a box that lost both slots to transient failures reachable.
8. If loading or `booti` fails, `reset`. The attempt is already counted.

`rootwait=15` makes the kernel panic when the root device does not appear within 15 seconds, and `panic=10` makes a kernel that cannot mount its root, or that panics, reboot after 10 seconds, so U-Boot counts the attempt. Our kernel has `CONFIG_PANIC_TIMEOUT=0`, so without `panic=10` it would hang.

Why a separate `ab.env` and not `saveenv`: on our U-Boot (2026.10, `mangopi_mcore_defconfig`) the environment is only in FAT (`CONFIG_ENV_IS_IN_FAT=y`, interface `mmc`, device `:auto`, which means the boot MMC device and its first bootable partition, file `uboot.env`, `CONFIG_ENV_SIZE=0x10000`, no redundant copy; `CONFIG_ENV_IS_IN_MMC` is off on sunxi). `saveenv` writes the whole environment, including `bootcmd` and every default, to `uboot.env`. After that, U-Boot uses only that file and ignores new defaults from a U-Boot upgrade. Linux would also need `fw_setenv` (libubootenv, not packaged in Alpine 3.24) configured with the exact environment size. A three-line text file avoids all of that, and Linux can read and write it with a shell script. Both methods use the same FAT write code in U-Boot, so the power-loss risk is the same: if `ab.env` is torn, the script uses the defaults (`A B`, 3, 3), which boots slot A.

## Updates

`blikvm-slot` (run as root) manages the slots and the boot partition (mounted at `/run/blikvm/boot` only while it works):

```
blikvm-slot status          booted slot, boot order, attempts left
blikvm-slot install DIR     write the bundle in DIR into the inactive slot and boot it next
blikvm-slot activate A|B    boot the given slot first next time, with 3 attempts
blikvm-slot confirm         mark the booted slot good (blikvm-boot-ok runs this)
```

Update flow:

In the web UI: Settings > Software update, choose `out/update.tar`, enter the password. The helper unpacks it into `/data/system/update`, checks it (only the four files, size limits, `SHA256SUMS`, the squashfs, arm64 kernel and device tree magic numbers), runs `blikvm-slot install` and reboots. The rest is the same as below from step 3.

By hand:

1. Copy `out/update/` to the box, for example to `/data/update/`.
2. `sudo blikvm-slot install /data/update`:
   1. checks that `SHA256SUMS` lists all three files and matches them, and that `root.sqfs` fits the slot;
   2. sets the inactive slot's counter to 0, so a half-written slot is never booted;
   3. writes `root.sqfs` to the inactive partition with `dd`, drops the page cache, and checks the data read back from the card against `SHA256SUMS`;
   4. copies `Image` and `board.dtb` into `/<slot>/` on the boot partition, each to a temporary file that is read back and checked before `mv`;
   5. sets `BOOT_ORDER` to `<new> <old>` and both counters to 3, so the running slot stays a valid fallback even after a last-resort boot.

   `blikvm-slot` holds a lock (`/run/blikvm/slot.lock`), so an install cannot overlap the boot-time `confirm`. It refuses to work if the slot on the kernel command line is not the slot of the mounted root, for example when a second card with the same disk ID is attached.
3. `sudo reboot`. U-Boot boots the new slot and counts the attempt.
4. On the new slot, `blikvm-boot-ok` runs after all other services. If `eth0` exists (the Ethernet driver probed), `sshd` runs and, when installed, `blikvmd` runs, it confirms the slot: `BOOT_ORDER=<new> <old>`, counter 3. If the check fails, it reboots, so U-Boot counts another attempt.
5. After 3 failed attempts U-Boot boots the old slot, which confirms itself. The failed slot keeps 0 attempts until the next install.

The running slot is never written, so a power loss during an update leaves the box on the old slot. The boot script (`/boot.scr`) is shared by both slots and is not part of the update bundle; changing it means writing the FAT partition by hand.

## Recovery over serial

Connect to the UART at 115200 8N1 and log in as `admin` with the admin password; `sudo` (with the same password) gives a root shell. Before setup nobody can log in on serial: set the password from the web UI with the code on the front screen first, or put an `authorized_keys` file on the boot partition and use SSH, where sudo needs no password until setup. If the password is lost, a factory reset from the web UI is not possible; remove the card and either write `sdcard.img` again or delete `system/shadow` on the data partition (p4, ext4) from another machine, which brings the account back to "no password" at the next boot.

Useful commands on the console:

```
sudo blikvm-slot status
sudo blikvm-slot activate A        boot slot A next time
logread                            system log since boot
rc-status
```

From U-Boot (press a key during boot; `CONFIG_BOOTDELAY=0` makes this hard, so interrupt with a key held down at power-on): `load mmc 0:1 ${loadaddr} ab.env; md.b ${loadaddr} 40` shows the state, and deleting `ab.env` from another machine resets it to `A B`, 3, 3.

## blikvmd integration

The rootfs expects:

- `blikvmd/Dockerfile` with a `rootfs` stage that contains `/usr/sbin/blikvmd` (static, linux/arm64);
- the daemon keeps state under `/var/lib/blikvmd` (on `/data/blikvmd`) and virtual-media images under `/var/lib/blikvmd/images`;
- blikvmd has no configuration file in the image: its defaults are built in, and the settings that users change are in `/data/system/settings.yaml`, written by the root helper. The optional `/data/system/blikvmd-override.yaml` is for development and tests.
- The daemon runs as user `blikvmd` (see `blikvmd-prepare`). Its login password is the admin account's Linux password; change it in Settings or with `sudo passwd admin`. `blikvmd atx-release` still runs as root in the service's `stop_post`.

## Testing in QEMU

`test/qemu/run.sh OUTDIR WORKDIR` (set `QEMU_IMAGE` and `QEMU_NAME` to change the image tag and container name for parallel runs) runs the card image in `qemu-system-aarch64 -M virt` inside a container, with U-Boot `qemu_arm64_defconfig` (plus FAT write, `PREBOOT` setting `ab_console=ttyAMA0`, `fdt_addr_r` and `loadaddr`) running the real `boot.scr`. `PREBOOT` also sets `ab_fdt` to `${fdtcontroladdr}`, so the kernel gets the device tree that QEMU generated (a device tree dumped with `-M virt,dumpdtb=` hung the kernel before its first console message). Our H616 kernel cannot boot on `virt` (no PCI and no `CONFIG_VIRTIO_BLK`), so the test puts Alpine's `linux-virt` kernel and a small initramfs (it loads virtio and filesystem modules, then mounts `root=PARTUUID=` and switches to it) into each slot directory. The root slots are the real `root.sqfs`. The test needs a private key (`TEST_KEY`, default `~/.ssh/id_blikvm`); it puts the public key on the boot partition as `authorized_keys`, as an owner would.

The test covers: boot to the default runlevel, read-only squashfs root, first-boot growth and formatting of `/data`, the SSH key import from the boot partition, persistence of `/data` and of the host key across reboot and update, key-only SSH with password and root login refused, listening ports, the rootless blikvmd and its root helper, the web setup with the code and the system password (shadow, sudo before and after setup, serial login refused before and accepted after), the settings API (cross-origin and current password checks, SSH keys added, used and removed, Wi-Fi config rendering checked by `wpa_supplicant`, the region, SSH password login on and off, SSH off, device settings restarting blikvmd, a network change that reverts by itself, a static setup confirmed from a new connection that survives a reboot, a password change), the early `eth0` link-up (frames leave before `networking` starts) and a boot where the link comes up 2 seconds after it (as with the board's PHY), the kernel load at a 2 MiB boundary without the "Moving Image" copy, blikvmd answering HTTPS and `/api/status` while the USB gadget is still starting, an update into slot B uploaded through the web UI (and a corrupt one refused), fallback after three failed boots of an unbootable slot, fallback after three failed health checks, a factory reset, and the last-resort boot.

## Known limitations

- Not tested on the board. The QEMU test uses a different kernel and an initramfs, and U-Boot `qemu_arm64` instead of `mangopi_mcore` (bootstd instead of the legacy `distro_bootcmd`; both set `devtype`, `devnum`, `distro_bootpart` and `prefix` for the script).
- No hardware watchdog. A kernel that hangs without a panic (for example in a driver) stays hung and the attempt is never finished. To fix it, enable `CONFIG_WATCHDOG_AUTOSTART` with `CONFIG_WDT_SUNXI` in U-Boot, set `CONFIG_WATCHDOG_OPEN_TIMEOUT` in the kernel (`CONFIG_WATCHDOG_HANDLE_BOOT_ENABLED=y` is already set), and run busybox `watchdog` from sysinit.
- The health check does not check DHCP or a working network path, only that `eth0` exists, so a missing DHCP server does not cause reboots. It checks that the blikvmd supervisor runs, not that the daemon stays up.
- If power fails during the first-boot `mke2fs`, the marker is gone and p4 has no filesystem. `/data` then stays unmounted (the box still boots with a temporary host key). Recover by writing the card again or by running `mke2fs -t ext4 -L blikvm-data` on p4 from the serial console.
- Update bundles are not signed.
- QEMU has no USB device controller, capture device, GPIO, framebuffer or backlight, so the rootless device hand-over in `blikvmd-prepare` and the `mdev` rules are verified only on the board.
- QEMU has no Wi-Fi (the test kernel has no cfg80211), so `iw reg set` and a Wi-Fi connection are verified only on the board. The rtw88 driver may keep the region programmed in the chip.
