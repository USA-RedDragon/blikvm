test -n "${ab_console}" || setenv ab_console ttyS0,115200
setenv ab_file ${prefix}ab.env
setenv ab_dev ${devtype} ${devnum}:${distro_bootpart}

setenv BOOT_ORDER
setenv BOOT_A_LEFT
setenv BOOT_B_LEFT
if load ${ab_dev} ${loadaddr} ${ab_file}; then
	env import -t ${loadaddr} ${filesize} BOOT_ORDER BOOT_A_LEFT BOOT_B_LEFT
fi
if test "${BOOT_ORDER}" != "A B" -a "${BOOT_ORDER}" != "B A"; then
	setenv BOOT_ORDER "A B"
fi
if test "${BOOT_A_LEFT}" != 0 -a "${BOOT_A_LEFT}" != 1 -a "${BOOT_A_LEFT}" != 2 -a "${BOOT_A_LEFT}" != 3; then
	setenv BOOT_A_LEFT 3
fi
if test "${BOOT_B_LEFT}" != 0 -a "${BOOT_B_LEFT}" != 1 -a "${BOOT_B_LEFT}" != 2 -a "${BOOT_B_LEFT}" != 3; then
	setenv BOOT_B_LEFT 3
fi
echo "A/B: order ${BOOT_ORDER}, A has ${BOOT_A_LEFT} attempts, B has ${BOOT_B_LEFT}"

setenv ab_slot
setenv ab_extra
for s in ${BOOT_ORDER}; do
	if test -z "${ab_slot}"; then
		if test "${s}" = A -a ${BOOT_A_LEFT} -gt 0; then
			setexpr BOOT_A_LEFT ${BOOT_A_LEFT} - 1
			setenv ab_slot A
		elif test "${s}" = B -a ${BOOT_B_LEFT} -gt 0; then
			setexpr BOOT_B_LEFT ${BOOT_B_LEFT} - 1
			setenv ab_slot B
		fi
	fi
done

if test -n "${ab_slot}"; then
	env export -t ${loadaddr} BOOT_ORDER BOOT_A_LEFT BOOT_B_LEFT
	if save ${ab_dev} ${loadaddr} ${ab_file} ${filesize}; then
		true
	else
		echo "A/B: could not save ${ab_file}, this attempt is not counted"
		setenv ab_extra blikvm.nocount
	fi
	echo "A/B: booting slot ${ab_slot}"
else
	echo "A/B: no bootable slot"
	for s in ${BOOT_ORDER}; do
		test -n "${ab_slot}" || setenv ab_slot ${s}
	done
	setenv ab_extra blikvm.lastresort
	echo "A/B: last resort, booting slot ${ab_slot} without counting"
fi

if test "${ab_slot}" = A; then
	setenv ab_part 2
else
	setenv ab_part 3
fi
part uuid ${devtype} ${devnum}:${ab_part} ab_uuid

setenv bootargs "console=${ab_console} root=PARTUUID=${ab_uuid} rootfstype=squashfs ro rootwait=15 panic=10 blikvm.slot=${ab_slot} ${ab_extra} usb-storage.quirks=0x2537:0x1066:u,0x2537:0x1068:u"

echo "A/B: bootargs ${bootargs}"

# Load the kernel where it runs: booti moves an Image with text_offset 0
# to the next 2 MiB boundary, so load it there and skip the copy.
setexpr ab_kaddr ${kernel_addr_r} + 0x1fffff
setexpr ab_kaddr ${ab_kaddr} / 0x200000
setexpr ab_kaddr ${ab_kaddr} * 0x200000

setenv ab_initrd -
setenv ab_fdt_addr
echo "A/B: loading the slot ${ab_slot} kernel at 0x${ab_kaddr}"
if load ${ab_dev} ${ab_kaddr} ${prefix}${ab_slot}/Image; then
	if test -n "${ab_fdt}"; then
		setenv ab_fdt_addr ${ab_fdt}
	elif load ${ab_dev} ${fdt_addr_r} ${prefix}${ab_slot}/board.dtb; then
		setenv ab_fdt_addr ${fdt_addr_r}
	fi
	if test -n "${ab_fdt_addr}"; then
		if test -e ${ab_dev} ${prefix}${ab_slot}/initrd; then
			load ${ab_dev} ${ramdisk_addr_r} ${prefix}${ab_slot}/initrd && setenv ab_initrd ${ramdisk_addr_r}:${filesize}
		fi
		booti ${ab_kaddr} ${ab_initrd} ${ab_fdt_addr}
	fi
fi
echo "A/B: slot ${ab_slot} did not boot, resetting"
reset
