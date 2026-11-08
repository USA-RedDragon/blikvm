#!/bin/sh
set -eu

OUT=/out
SRC=/src
WORK=/work

START_MIB=4
BOOT_MIB=256
SLOT_MIB=512
DATA_MIB=16
DATA_MAGIC=BLIKVM-DATA-UNFORMATTED

: "${BUILD_ID:=unknown}"
: "${SOURCE_DATE_EPOCH:=$(date +%s)}"
export SOURCE_DATE_EPOCH
: "${HOST_UID:=0}"
: "${HOST_GID:=0}"
: "${JOBS:=8}"
if [ -z "${DISK_ID:-}" ]; then
	DISK_ID=$(od -An -N4 -tx4 /dev/urandom | tr -d ' ')
fi

for f in rootfs.tar Image sun50i-h616-mangopi-mcore.dtb u-boot-sunxi-with-spl.bin; do
	[ -f "$OUT/$f" ] || { echo "missing $OUT/$f" >&2; exit 1; }
done
[ -d "$OUT/modules/lib/modules" ] || { echo "missing $OUT/modules/lib/modules" >&2; exit 1; }

rm -rf "$WORK"
mkdir -p "$WORK/root"
ROOT="$WORK/root"

tar -xpf "$OUT/rootfs.tar" -C "$ROOT" --numeric-owner

rm -f "$ROOT/.dockerenv"
find "$ROOT/dev" -mindepth 1 -delete
for d in dev proc sys run data; do
	mkdir -p "$ROOT/$d"
	chmod 0755 "$ROOT/$d"
done
mkdir -p "$ROOT/tmp"
chmod 1777 "$ROOT/tmp"
echo blikvm >"$ROOT/etc/hostname"
printf '127.0.0.1\tlocalhost\n::1\t\tlocalhost\n127.0.1.1\tblikvm\n' >"$ROOT/etc/hosts"
rm -f "$ROOT/etc/resolv.conf"
chmod 0644 "$ROOT/etc/hostname" "$ROOT/etc/hosts"
ln -s /run/resolv.conf "$ROOT/etc/resolv.conf"
grep -q serial-getty "$ROOT/etc/inittab" || { echo "unexpected /etc/inittab" >&2; exit 1; }
rm -rf "$ROOT/lib/modules"
cp -a "$OUT/modules/lib/modules" "$ROOT/lib/modules"
chown -R 0:0 "$ROOT/lib/modules"
printf 'BUILD_ID=%s\nBUILD_DATE=%s\n' "$BUILD_ID" "$(date -u -d "@$SOURCE_DATE_EPOCH" +%Y-%m-%dT%H:%M:%SZ)" >"$ROOT/etc/blikvm-release"

mkdir -p "$OUT/update"
mksquashfs "$ROOT" "$OUT/update/root.sqfs" -noappend -quiet -no-progress \
	-comp zstd -Xcompression-level 19 -b 256K -processors "$JOBS"
cp "$OUT/Image" "$OUT/update/Image"
cp "$OUT/sun50i-h616-mangopi-mcore.dtb" "$OUT/update/board.dtb"
(cd "$OUT/update" && sha256sum root.sqfs Image board.dtb >SHA256SUMS)

SQFS_SIZE=$(stat -c %s "$OUT/update/root.sqfs")
[ "$SQFS_SIZE" -le $((SLOT_MIB * 1024 * 1024)) ] || { echo "root.sqfs does not fit a ${SLOT_MIB} MiB slot" >&2; exit 1; }

mkimage -C none -A arm64 -T script -d "$SRC/u-boot/boot.cmd" "$OUT/boot.scr" >/dev/null
mkimage -C none -A arm64 -T script -d "$SRC/u-boot/boot.existing.cmd" "$OUT/boot.existing.scr" >/dev/null
cp "$SRC/u-boot/boot.cmd" "$OUT/boot.cmd"
cp "$SRC/u-boot/boot.existing.cmd" "$OUT/boot.existing.cmd"

printf 'BOOT_A_LEFT=3\nBOOT_B_LEFT=3\nBOOT_ORDER=A B\n' >"$WORK/ab.env"
BOOT_IMG="$WORK/boot.vfat"
truncate -s "${BOOT_MIB}M" "$BOOT_IMG"
mkfs.vfat -F 32 -S 512 -s 2 -n BLIKVM-BOOT -i "$DISK_ID" "$BOOT_IMG" >/dev/null
export MTOOLS_SKIP_CHECK=1
mmd -i "$BOOT_IMG" ::/A ::/B
for s in A B; do
	mcopy -i "$BOOT_IMG" "$OUT/update/Image" "::/$s/Image"
	mcopy -i "$BOOT_IMG" "$OUT/update/board.dtb" "::/$s/board.dtb"
done
mcopy -i "$BOOT_IMG" "$OUT/boot.scr" "$OUT/boot.cmd" "$WORK/ab.env" ::/

P1=$START_MIB
P2=$((P1 + BOOT_MIB))
P3=$((P2 + SLOT_MIB))
P4=$((P3 + SLOT_MIB))
END=$((P4 + DATA_MIB))

UBOOT_SIZE=$(stat -c %s "$OUT/u-boot-sunxi-with-spl.bin")
[ $((8192 + UBOOT_SIZE)) -le $((P1 * 1024 * 1024)) ] || { echo "U-Boot overlaps the boot partition" >&2; exit 1; }

IMG="$OUT/sdcard.img"
rm -f "$IMG" "$IMG.zst"
truncate -s "${END}M" "$IMG"
sfdisk -q "$IMG" <<SFDISK
label: dos
label-id: 0x$DISK_ID
unit: sectors

start=$((P1 * 2048)), size=$((BOOT_MIB * 2048)), type=c, bootable
start=$((P2 * 2048)), size=$((SLOT_MIB * 2048)), type=83
start=$((P3 * 2048)), size=$((SLOT_MIB * 2048)), type=83
start=$((P4 * 2048)), size=$((DATA_MIB * 2048)), type=83
SFDISK
dd if="$OUT/u-boot-sunxi-with-spl.bin" of="$IMG" bs=1024 seek=8 conv=notrunc status=none
dd if="$BOOT_IMG" of="$IMG" bs=1M seek="$P1" conv=notrunc,sparse status=none
dd if="$OUT/update/root.sqfs" of="$IMG" bs=1M seek="$P2" conv=notrunc status=none
dd if="$OUT/update/root.sqfs" of="$IMG" bs=1M seek="$P3" conv=notrunc status=none
printf '%s\n' "$DATA_MAGIC" | dd of="$IMG" bs=1M seek="$P4" conv=notrunc status=none

zstd -q -T"$JOBS" -10 "$IMG" -o "$IMG.zst"

chown -R "$HOST_UID:$HOST_GID" "$OUT/update" "$OUT/boot.scr" "$OUT/boot.existing.scr" \
	"$OUT/boot.cmd" "$OUT/boot.existing.cmd" "$IMG" "$IMG.zst"
rm -rf "$WORK"

echo "disk id:   0x$DISK_ID"
echo "root.sqfs: $SQFS_SIZE bytes"
ls -l "$IMG" "$IMG.zst" "$OUT/update"
