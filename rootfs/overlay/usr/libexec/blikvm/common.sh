# Shared helpers for the BliKVM boot services and tools. Source this file.

BLIKVM_BOOT_MNT=/run/blikvm/boot
BLIKVM_DATA_MAGIC=BLIKVM-DATA-UNFORMATTED

blikvm_root_part() {
	local majmin
	majmin=$(awk '$5 == "/" { m = $3 } END { print m }' /proc/self/mountinfo)
	[ -n "$majmin" ] && [ -e "/sys/dev/block/$majmin/partition" ] || return 1
	basename "$(readlink -f "/sys/dev/block/$majmin")"
}

blikvm_disk() {
	local root
	root=$(blikvm_root_part) || return 1
	basename "$(dirname "$(readlink -f "/sys/class/block/$root")")"
}

blikvm_part() {
	local p
	for p in /sys/class/block/"$1"/"$1"*; do
		[ -e "$p/partition" ] || continue
		if [ "$(cat "$p/partition")" = "$2" ]; then
			basename "$p"
			return 0
		fi
	done
	return 1
}

blikvm_current_slot() {
	local root
	root=$(blikvm_root_part) || return 1
	case "$(cat "/sys/class/block/$root/partition")" in
	2) echo A ;;
	3) echo B ;;
	*) return 1 ;;
	esac
}

blikvm_slot_partnum() {
	case "$1" in
	A) echo 2 ;;
	B) echo 3 ;;
	*) return 1 ;;
	esac
}

blikvm_other_slot() {
	case "$1" in
	A) echo B ;;
	B) echo A ;;
	*) return 1 ;;
	esac
}

blikvm_cmdline() {
	local arg
	for arg in $(cat /proc/cmdline); do
		case "$arg" in
		"$1"=*) echo "${arg#*=}"; return 0 ;;
		"$1") echo 1; return 0 ;;
		esac
	done
	return 1
}

blikvm_clock_floor() {
	local now stamp
	[ -e "$1" ] || return 0
	now=$(date +%s)
	stamp=$(stat -c %Y "$1")
	[ "$now" -lt "$stamp" ] || return 0
	date -s "@$stamp" >/dev/null
}
