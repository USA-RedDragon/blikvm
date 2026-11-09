#!/bin/sh
# Checks that blikvmd-run drives the ATX lines low before it runs blikvmd,
# with the same -config, and that blikvmd replaces the wrapper process.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
run=$here/../../rootfs/overlay/usr/libexec/blikvm/blikvmd-run
dir=$(mktemp -d "${TMPDIR:-$HOME/.cache}/blikvmd-run.XXXXXX")
trap 'rm -rf "$dir"' EXIT
cat > "$dir/blikvmd" <<'FAKE'
#!/bin/sh
echo "$PPID $*" >> "$LOG"
FAKE
chmod 755 "$dir/blikvmd"
fail=0
check() {
	if [ "$(cut -d' ' -f2- "$LOG")" != "$2" ]; then
		echo "FAIL: $1"
		cat "$LOG"
		fail=1
	fi
}
export LOG="$dir/log"
: > "$LOG"
"$run" "$dir/blikvmd" -debug -config /etc/x.toml
check "-config VALUE" "atx-release -config /etc/x.toml
-debug -config /etc/x.toml"
: > "$LOG"
"$run" "$dir/blikvmd" --config=/y.toml
check "--config=VALUE" "atx-release -config /y.toml
--config=/y.toml"
: > "$LOG"
"$run" "$dir/blikvmd"
check "no flags" "atx-release"
if [ "$(tail -n 1 "$LOG" | cut -d' ' -f1)" != $$ ]; then
	echo "FAIL: blikvmd does not replace the wrapper"
	cat "$LOG"
	fail=1
fi
[ "$fail" = 0 ] && echo PASS
exit "$fail"
