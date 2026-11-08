"""Boot the BliKVM card image under QEMU (U-Boot, A/B boot.scr, squashfs root) and check it."""

import os
import re
import shutil
import subprocess
import sys
import threading
import time

OUT = "/out"


def read_disk_id():
    with open(os.path.join(OUT, "sdcard.img"), "rb") as f:
        f.seek(440)
        return f"{int.from_bytes(f.read(4), 'little'):08x}"


DISK_ID = read_disk_id()
WORK = "/work"
QEMU_DIR = "/qemu"
CARD = f"{WORK}/card.img"
CARD_SIZE = 2 * 1024 * 1024 * 1024
SSH_PORT = 2222
KEY = "/root/.ssh/id_blikvm"
BOOT_TIMEOUT = 900

QEMU_BASE = [
    "nice", "-n", "19", "qemu-system-aarch64", "-cpu", "cortex-a53", "-smp", "2", "-m", "1024",
    "-display", "none", "-monitor", "none",
]

results = []


def log(msg):
    print(f"[test] {msg}", flush=True)


def check(name, ok, detail=""):
    results.append((name, bool(ok), detail))
    log(f"{'PASS' if ok else 'FAIL'}: {name}{(' | ' + detail) if detail else ''}")


def sh(*args, **kw):
    return subprocess.run(args, check=True, capture_output=True, text=True, **kw).stdout


class Qemu:
    def __init__(self):
        self.buf = ""
        self.pos = 0
        self.lock = threading.Lock()
        self.logf = open(f"{WORK}/serial.log", "a", buffering=1)
        cmd = QEMU_BASE + [
            "-M", "virt", "-bios", f"{QEMU_DIR}/u-boot.bin",
            "-drive", f"if=none,file={CARD},format=raw,id=hd0",
            "-device", "virtio-blk-pci,drive=hd0",
            "-netdev", f"user,id=n0,hostfwd=tcp:127.0.0.1:{SSH_PORT}-:22",
            "-device", "virtio-net-pci,netdev=n0",
            "-object", f"filter-dump,id=f0,netdev=n0,file={WORK}/net.pcap",
            "-device", "virtio-rng-pci",
            "-serial", "stdio",
        ]
        self.proc = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                     stderr=subprocess.STDOUT)
        threading.Thread(target=self._reader, daemon=True).start()

    def _reader(self):
        while True:
            data = self.proc.stdout.read1(4096)
            if not data:
                break
            text = data.decode("utf-8", "replace").replace("\r", "")
            self.logf.write(text)
            with self.lock:
                self.buf += text

    def expect(self, pattern, timeout=BOOT_TIMEOUT):
        rx = re.compile(pattern)
        end = time.time() + timeout
        while time.time() < end:
            with self.lock:
                m = rx.search(self.buf, self.pos)
                if m:
                    self.pos = m.end()
                    return m
            if self.proc.poll() is not None:
                raise RuntimeError(f"QEMU exited while waiting for {pattern!r}")
            time.sleep(0.2)
        raise TimeoutError(f"timeout waiting for {pattern!r}")

    def since(self, start):
        with self.lock:
            return self.buf[start:]

    def mark(self):
        with self.lock:
            return len(self.buf)

    def send(self, text):
        self.proc.stdin.write(text.encode())
        self.proc.stdin.flush()

    def wait_exit(self, timeout=300):
        self.proc.wait(timeout=timeout)


def ssh_cmd(user="admin", extra=(), key=KEY):
    return ["ssh", "-p", str(SSH_PORT), "-i", key, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
            "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
            "-o", "LogLevel=ERROR", *extra, f"{user}@127.0.0.1"]


def ssh(cmd, user="admin", extra=(), stdin=None, check_rc=True, timeout=600, key=KEY):
    p = subprocess.run(ssh_cmd(user, extra, key) + [cmd], capture_output=True, text=stdin is None,
                       stdin=stdin, timeout=timeout)
    out = p.stdout if isinstance(p.stdout, str) else p.stdout.decode()
    err = p.stderr if isinstance(p.stderr, str) else p.stderr.decode()
    if check_rc and p.returncode != 0:
        raise RuntimeError(f"ssh {cmd!r} failed ({p.returncode}): {out}{err}")
    return p.returncode, out + err


def wait_ssh(timeout=BOOT_TIMEOUT):
    end = time.time() + timeout
    while time.time() < end:
        try:
            rc, out = ssh("true", check_rc=False, timeout=30)
            if rc == 0:
                return
        except subprocess.TimeoutExpired:
            pass
        time.sleep(3)
    raise TimeoutError("ssh did not come up")


def host_key():
    out = subprocess.run(["ssh-keyscan", "-p", str(SSH_PORT), "-t", "ed25519", "127.0.0.1"],
                         capture_output=True, text=True).stdout
    return out.split()[-1] if out.strip() else ""


def fat_offset(img):
    out = sh("sfdisk", "-J", img)
    import json
    parts = json.loads(out)["partitiontable"]["partitions"]
    return parts[0]["start"] * 512


def mtools(img, *args):
    env = dict(os.environ, MTOOLS_SKIP_CHECK="1")
    return subprocess.run([args[0], "-i", f"{img}@@{fat_offset(img)}", *args[1:]], check=True,
                          capture_output=True, text=True, env=env).stdout


def read_ab(img):
    return mtools(img, "mtype", "::/ab.env").replace("\0", "").strip()


def make_bundle(name, build_id=None, mutate=None, garbage=False):
    d = f"{WORK}/bundle-{name}"
    shutil.rmtree(d, ignore_errors=True)
    os.makedirs(d)
    if garbage:
        with open(f"{d}/root.sqfs", "wb") as f:
            f.write(os.urandom(4 * 1024 * 1024))
    else:
        root = f"{WORK}/root-{name}"
        shutil.rmtree(root, ignore_errors=True)
        sh("unsquashfs", "-q", "-n", "-d", root, f"{OUT}/update/root.sqfs")
        rel = f"{root}/etc/blikvm-release"
        with open(rel) as f:
            text = f.read()
        with open(rel, "w") as f:
            f.write(re.sub(r"BUILD_ID=.*", f"BUILD_ID={build_id}", text))
        if mutate:
            mutate(root)
        sh("mksquashfs", root, f"{d}/root.sqfs", "-noappend", "-quiet", "-no-progress",
           "-comp", "zstd", "-b", "256K", "-processors", "4")
        shutil.rmtree(root)
    shutil.copy(f"{QEMU_DIR}/Image", f"{d}/Image")
    shutil.copy(f"{WORK}/virt.dtb", f"{d}/board.dtb")
    sh("sh", "-c", "sha256sum root.sqfs Image board.dtb > SHA256SUMS", cwd=d)
    return d


def push_bundle(d):
    ssh("sudo rm -rf /data/update && sudo mkdir -p /data/update")
    for name in ("root.sqfs", "Image", "board.dtb", "SHA256SUMS"):
        with open(f"{d}/{name}", "rb") as f:
            ssh(f"sudo sh -c 'cat > /data/update/{name}'", stdin=f)


def boot_slot(q, slot):
    m = q.expect(r"A/B: order ([AB] [AB]), A has (\d) attempts, B has (\d)")
    q.expect(rf"A/B: booting slot {slot}")
    return m.groups()


def prepare():
    os.makedirs("/root/.ssh", mode=0o700, exist_ok=True)
    shutil.copy("/keys/id_blikvm", KEY)
    os.chmod(KEY, 0o600)
    for f in ("card.img", "serial.log"):
        if os.path.exists(f"{WORK}/{f}"):
            os.remove(f"{WORK}/{f}")
    subprocess.run(QEMU_BASE + ["-M", f"virt,dumpdtb={WORK}/virt.dtb"], check=True,
                   capture_output=True)
    shutil.copy(f"{OUT}/sdcard.img", CARD)
    os.truncate(CARD, CARD_SIZE)
    for slot in ("A", "B"):
        mtools(CARD, "mcopy", "-o", f"{QEMU_DIR}/Image", f"::/{slot}/Image")
        mtools(CARD, "mcopy", "-o", f"{WORK}/virt.dtb", f"::/{slot}/board.dtb")
        mtools(CARD, "mcopy", "-o", f"{QEMU_DIR}/initrd", f"::/{slot}/initrd")


def first_boot(q):
    log("boot 1: fresh card")
    counts = boot_slot(q, "A")
    check("U-Boot read initial A/B state", counts == ("A B", "3", "3"), str(counts))
    q.expect(r"First boot: creating the data filesystem")
    q.expect(r"blikvm-slot: slot A confirmed")
    wait_ssh()

    rc, out = ssh("rc-status -r")
    check("OpenRC reached the default runlevel", out.strip() == "default", out.strip())
    rc, out = ssh("for r in sysinit boot default; do rc-status $r; done")
    log("rc-status:\n" + out)
    bad = re.findall(r"^\s*(\S+)\s+\[\s*(crashed|failed|stopped|starting|inactive)\s*\]", out, re.M)
    check("every sysinit, boot and default service is started", not bad, str(bad))
    rc, out = ssh("cat /proc/cmdline")
    check("kernel booted slot A with PARTUUID root", "blikvm.slot=A" in out and f"root=PARTUUID={DISK_ID}-02" in out, out.strip())
    rc, out = ssh("grep ' / ' /proc/mounts")
    check("root is squashfs mounted read-only", re.search(r" / squashfs ro[ ,]", out), out.strip())
    rc, out = ssh("touch /etc/x", check_rc=False)
    check("root refuses writes", rc != 0 and "Read-only" in out, out.strip())
    rc, out = ssh("grep -E ' (/tmp|/var/log|/run|/data) ' /proc/mounts")
    log(out)
    check("/data is ext4 read-write", re.search(r" /data ext4 rw,", out), "")
    check("/tmp and /var/log are tmpfs", re.search(r" /tmp tmpfs ", out) and re.search(r" /var/log tmpfs ", out), "")
    rc, out = ssh("df -k /data | tail -1")
    size_kb = int(out.split()[1])
    check("first boot grew /data to the end of the 2 GiB disk", size_kb > 600 * 1024, f"{size_kb} KiB")
    rc, out = ssh("sudo netstat -tulpn")
    log("netstat:\n" + out)
    listen = [l for l in out.splitlines() if "LISTEN" in l or l.startswith("udp")]
    tcp_ports = sorted({l.split()[3].rsplit(":", 1)[1] for l in listen if l.startswith("tcp")})
    udp = [l for l in listen if l.startswith("udp")]
    check("only sshd and blikvmd listen on TCP", set(tcp_ports) == {"22", "80", "443"}, str(tcp_ports))
    check("no UDP sockets listen on a well-known port (ntpd is client-only)",
          all(int(l.split()[3].rsplit(':', 1)[1]) > 1023 or ":68 " in l for l in udp), str(udp))
    rc, out = ssh("rc-service blikvmd status", check_rc=False)
    check("blikvmd service is started", "started" in out, out.strip())
    check_rootless()
    rc, out = ssh("sudo logread | grep blikvmd", check_rc=False)
    check("blikvmd waits for setup before serving the UI", "no password is set" in out and "code=" in out, out.strip()[-300:])
    check("blikvmd output is logged as daemon.info, not daemon.err",
          "daemon.info blikvmd" in out and "daemon.err blikvmd" not in out, "")
    rc, out = ssh("/usr/sbin/blikvmd version; sed -n 's/^BUILD_ID=//p' /etc/blikvm-release")
    lines = out.split()
    check("blikvmd reports the image build ID as its version",
          len(lines) >= 2 and lines[-1] != "dev" and lines[-1] in lines[0], out.strip().replace("\n", "; "))
    rc, out = ssh("sudo id -u")
    check("sudo gives root to admin", out.strip() == "0", out.strip())
    rc, out = ssh("sudo blikvm-slot status")
    log(out)
    check("slot A confirmed with 3 attempts", "booted slot:   A" in out and "A attempts:    3" in out, "")
    rc, out = ssh("true", extra=("-o", "PubkeyAuthentication=no", "-o", "PreferredAuthentications=password,keyboard-interactive"), check_rc=False)
    check("password login is refused", rc != 0 and "Permission denied (publickey)" in out, out.strip())
    rc, out = ssh("true", user="root", check_rc=False)
    check("root login with a valid key is refused", rc != 0 and "Permission denied" in out, out.strip())
    data_key = f"{WORK}/id_data"
    for f in (data_key, data_key + ".pub"):
        if os.path.exists(f):
            os.remove(f)
    sh("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", data_key)
    rc, out = ssh("true", key=data_key, check_rc=False)
    check("an unknown key is refused", rc != 0 and "Permission denied" in out, out.strip())
    with open(data_key + ".pub", "rb") as f:
        ssh("sudo sh -c 'cat > /data/ssh/authorized_keys/admin'", stdin=f)
    rc, out = ssh("id -un", key=data_key, check_rc=False)
    check("a key added in /data/ssh/authorized_keys works", rc == 0 and out.strip() == "admin", out.strip())
    rc, out = ssh("sudo grep -E '^(root|admin):' /etc/shadow")
    check("root is locked and admin has no password", "root:!:" in out and "admin:*:" in out, out.strip())
    rc, out = ssh("hostname; cat /etc/resolv.conf; ls -l /etc/resolv.conf; cat /etc/hosts")
    log(out)
    check("hostname and resolv.conf set up", out.startswith("blikvm") and "nameserver" in out, "")
    rc, out = ssh("sudo sysctl kernel.kptr_restrict kernel.dmesg_restrict net.ipv4.conf.all.accept_redirects user.max_user_namespaces")
    check("hardening sysctls applied", "kernel.kptr_restrict = 2" in out and "user.max_user_namespaces = 0" in out, out.strip().replace("\n", "; "))
    rc, out = ssh("logread | tail -n 5")
    check("syslog keeps a RAM log readable with logread", rc == 0 and out.strip(), "")

    start = q.mark()
    q.send("\r")
    q.expect(r"blikvm:~\$ ", timeout=60)
    q.send("id\r")
    m = q.expect(r"uid=\d+\((\w+)\)", timeout=60)
    check("serial console logs in as admin", m.group(1) == "admin", m.group(0))
    q.send("exit\r")

    ssh("sudo sh -c 'echo persist-123 > /data/persist-test'")
    rc, out = ssh("cat /data/dhcp/eth0.ip", check_rc=False)
    check("the DHCP lease address is saved on /data", out.strip() == "10.0.2.15", out.strip())
    global DHCP_MARK
    DHCP_MARK = check_dhcp_first_boot()
    return host_key()


def check_rootless():
    rc, out = ssh("pid=$(cat /run/blikvmd.pid); child=$(pgrep -P $pid | head -n 1); "
                  "sudo grep -E '^(Uid|Gid|CapInh|CapPrm|CapEff|CapAmb|NoNewPrivs):' /proc/$child/status; id -u blikvmd")
    st = dict(l.split(":", 1) for l in out.splitlines() if ":" in l)
    uid = out.split()[-1]
    check("blikvmd runs as the blikvmd user, not root",
          st.get("Uid", "").split() == [uid] * 4 and uid != "0", st.get("Uid", "").strip())
    caps = {k: st.get(k, "").strip() for k in ("CapPrm", "CapEff", "CapAmb")}
    check("blikvmd has only CAP_NET_BIND_SERVICE (permitted, effective, ambient)",
          set(caps.values()) == {"0000000000000400"}, str(caps))
    check("blikvmd runs with no_new_privs", st.get("NoNewPrivs", "").strip() == "1", st.get("NoNewPrivs", ""))
    rc, out = ssh("sudo netstat -tlnp | grep blikvmd")
    ports = sorted({l.split()[3].rsplit(":", 1)[1] for l in out.splitlines()})
    check("blikvmd without root still listens on 80 and 443", ports == ["443", "80"], str(ports))
    rc, out = ssh("sudo stat -c '%U:%G %a' /data/blikvmd; sudo find /data/blikvmd ! -user blikvmd | wc -l")
    check("the blikvmd state dir is blikvmd:blikvmd 0700 and owns all its files",
          out.split() == ["blikvmd:blikvmd", "700", "0"], out.strip().replace("\n", "; "))
    rc, out = ssh("if [ -e /dev/sun50i-ve ]; then stat -c '%U:%G %a' /dev/sun50i-ve; else echo absent; fi")
    check("the video engine node is root:blikvmd 660 when it exists",
          out.strip() in ("absent", "root:blikvmd 660"), out.strip())
    rc, out = ssh("cat /proc/sys/kernel/hotplug; rc-service blikvmd-prepare status")
    check("mdev is the hotplug helper and blikvmd-prepare ran", out.startswith("/sbin/mdev") and "started" in out,
          out.strip().replace("\n", "; "))
    rc, out = ssh("stat -c '%F %U:%G %a' /run/blikvm/reboot; rc-service blikvm-reboot status")
    check("the reboot FIFO is root:blikvmd 620 and its helper runs",
          out.startswith("fifo root:blikvmd 620") and "started" in out, out.strip().replace("\n", "; "))
    rc, out = ssh("printf reboot > /run/blikvm/reboot", check_rc=False)
    check("another user cannot send a reboot request", rc != 0 and "Permission denied" in out, out.strip())
    rc, out = ssh("sudo -u nobody sh -c 'printf reboot > /run/blikvm/reboot'", check_rc=False)
    check("user nobody cannot send a reboot request either", rc != 0 and "Permission denied" in out, out.strip())
    rc, out = ssh("sudo -u blikvmd test -w /run/blikvm/reboot && echo writable")
    check("the blikvmd user can reach the reboot helper", out.strip() == "writable", out.strip())


def reboot_via_helper(q):
    log("reboot through the blikvmd reboot helper")
    ssh("sudo -u blikvmd sh -c 'printf \"reboot\\n\" > /run/blikvm/reboot'", check_rc=False)
    q.expect(r"U-Boot 20\d\d", timeout=300)
    check("a request from the blikvmd user reboots through the helper", True, "")


def reboot(q):
    ssh("sudo reboot", check_rc=False)


def dhcp_packets(path=f"{WORK}/net.pcap"):
    """Return (message type, options dict) for each DHCP packet a client sent, in order."""
    import struct
    with open(path, "rb") as f:
        data = f.read()
    pos, out = 24, []
    while pos + 16 <= len(data):
        incl = struct.unpack_from("<I", data, pos + 8)[0]
        frame = data[pos + 16:pos + 16 + incl]
        pos += 16 + incl
        if len(frame) < 42 or frame[12:14] != b"\x08\x00" or frame[23] != 17:
            continue
        ihl = (frame[14] & 0x0F) * 4
        udp = 14 + ihl
        sport, dport = struct.unpack_from(">HH", frame, udp)
        if (sport, dport) != (68, 67):
            continue
        bootp = frame[udp + 8:]
        if bootp[236:240] != b"\x63\x82\x53\x63":
            continue
        opts, i = {}, 240
        while i < len(bootp) and bootp[i] != 255:
            if bootp[i] == 0:
                i += 1
                continue
            code, ln = bootp[i], bootp[i + 1]
            opts[code] = bootp[i + 2:i + 2 + ln]
            i += 2 + ln
        out.append((opts.get(53, b"\0")[0], opts))
    return out


def check_dhcp_first_boot():
    pkts = dhcp_packets()
    disc = [o for t, o in pkts if t == 1]
    check("DHCP sends the hostname (option 12)", disc and disc[0].get(12) == b"blikvm",
          str(disc[0].get(12) if disc else None))
    cid = disc[0].get(61) if disc else None
    check("DHCP sends the MAC as client identifier (option 61)", cid and cid[0] == 1 and len(cid) == 7,
          cid.hex() if cid else "")
    return len(pkts), cid


def check_dhcp_after_reboot(start, cid1):
    pkts = dhcp_packets()
    before, after = pkts[:start], pkts[start:]
    check("no DHCPRELEASE is sent on reboot", not [t for t, _ in pkts if t == 7],
          str([t for t, _ in pkts]))
    disc = [o for t, o in after if t in (1, 3)]
    req = disc[0].get(50) if disc else None
    check("after a reboot DHCP asks for the previous address (option 50)",
          req is not None and ".".join(str(b) for b in req) == "10.0.2.15",
          ".".join(str(b) for b in req) if req else str(disc[:1]))
    check("the client identifier is the same after a reboot", disc and disc[0].get(61) == cid1, "")


def second_boot(q, key1):
    log("boot 2: reboot, check persistence")
    counts = boot_slot(q, "A")
    check("U-Boot saw the confirmed state after boot 1", counts == ("A B", "3", "3"), str(counts))
    q.expect(r"blikvm-slot: slot A confirmed")
    wait_ssh()
    check_dhcp_after_reboot(*DHCP_MARK)
    rc, out = ssh("cat /data/persist-test")
    check("/data content survives a reboot", out.strip() == "persist-123", out.strip())
    key2 = host_key()
    check("SSH host key survives a reboot", key1 and key1 == key2, key2[:20])
    rc, out = ssh("sudo ls -l /data/ssh/")
    log(out)
    return key2


def update_to_b(q, key):
    log("update: install a new image into slot B")
    d = make_bundle("good", "qemu-test-B")
    push_bundle(d)
    rc, out = ssh("sudo blikvm-slot install /data/update")
    log(out)
    rc, out = ssh("sudo blikvm-slot status")
    check("install switched the order to B first", "boot order:    B A" in out and "B attempts:    3" in out, out.replace("\n", "; "))
    reboot(q)
    counts = boot_slot(q, "B")
    check("U-Boot booted the new slot B", counts == ("B A", "3", "3"), str(counts))
    q.expect(r"blikvm-slot: slot B confirmed")
    wait_ssh()
    rc, out = ssh("cat /etc/blikvm-release; grep ' / ' /proc/mounts")
    check("slot B runs the updated image from vda3", "BUILD_ID=qemu-test-B" in out and "vda3" in out, out.strip().replace("\n", "; "))
    rc, out = ssh("cat /data/persist-test")
    check("/data survives the update", out.strip() == "persist-123", out.strip())
    check("SSH host key survives the update", host_key() == key, "")


def broken_a(q):
    log("fallback: install an unbootable image into slot A")
    d = make_bundle("broken", garbage=True)
    push_bundle(d)
    rc, out = ssh("sudo blikvm-slot install /data/update")
    log(out)
    reboot(q)
    seen = []
    for expected in (("A B", "3", "3"), ("A B", "2", "3"), ("A B", "1", "3")):
        seen.append(boot_slot(q, "A"))
        q.expect(r"initramfs: cannot mount")
        q.expect(r"Kernel panic|Rebooting in")
    seen.append(boot_slot(q, "B"))
    check("broken slot A was tried 3 times, then B booted",
          seen == [("A B", "3", "3"), ("A B", "2", "3"), ("A B", "1", "3"), ("A B", "0", "3")], str(seen))
    q.expect(r"blikvm-slot: slot B confirmed")
    wait_ssh()
    rc, out = ssh("sudo blikvm-slot status")
    check("after fallback B is first and A has no attempts left",
          "booted slot:   B" in out and "boot order:    B A" in out and "A attempts:    0" in out, out.replace("\n", "; "))


def unhealthy_a(q):
    log("health check: install an image whose sshd cannot start into slot A")

    def break_sshd(root):
        with open(f"{root}/etc/ssh/sshd_config", "a") as f:
            f.write("ThisIsNotAnOption yes\n")

    d = make_bundle("unhealthy", "qemu-test-unhealthy", mutate=break_sshd)
    push_bundle(d)
    ssh("sudo blikvm-slot install /data/update")
    reboot(q)
    seen = []
    for _ in range(3):
        seen.append(boot_slot(q, "A"))
        q.expect(r"Rebooting so that U-Boot counts this failed attempt")
    seen.append(boot_slot(q, "B"))
    check("unhealthy slot A rebooted itself 3 times, then B booted",
          seen == [("A B", "3", "3"), ("A B", "2", "3"), ("A B", "1", "3"), ("A B", "0", "3")], str(seen))
    q.expect(r"blikvm-slot: slot B confirmed")
    wait_ssh()


def last_resort():
    log("last resort: both slots out of attempts")
    with open(f"{WORK}/ab.env", "w") as f:
        f.write("BOOT_A_LEFT=0\nBOOT_B_LEFT=0\nBOOT_ORDER=B A\n")
    mtools(CARD, "mcopy", "-o", f"{WORK}/ab.env", "::/ab.env")
    q = Qemu()
    q.expect(r"A/B: no bootable slot")
    q.expect(r"A/B: last resort, booting slot B without counting")
    q.expect(r"blikvm-slot: slot B confirmed")
    wait_ssh()
    rc, out = ssh("cat /proc/cmdline; sudo blikvm-slot status")
    check("last-resort boot of B came up and confirmed B",
          "blikvm.lastresort" in out and "B attempts:    3" in out, out.replace("\n", "; "))
    return q


def main():
    prepare()
    log(f"initial ab.env: {read_ab(CARD)!r}")
    q = Qemu()
    try:
        key = first_boot(q)
        reboot_via_helper(q)
        key = second_boot(q, key)
        update_to_b(q, key)
        broken_a(q)
        unhealthy_a(q)
        ssh("sudo poweroff", check_rc=False)
        q.wait_exit()
        log(f"ab.env after power-off: {read_ab(CARD)!r}")
        q = last_resort()
        ssh("sudo poweroff", check_rc=False)
        q.wait_exit()
        check("clean power-off", q.proc.returncode == 0, str(q.proc.returncode))
    except Exception as e:
        check("test run completed", False, repr(e))
    finally:
        if q.proc.poll() is None:
            q.proc.kill()
    failed = [r for r in results if not r[1]]
    log(f"{len(results) - len(failed)} passed, {len(failed)} failed")
    for name, ok, detail in results:
        print(f"{'PASS' if ok else 'FAIL'}  {name}  {detail}")
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
