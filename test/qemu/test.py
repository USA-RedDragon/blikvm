"""Boot the BliKVM card image under QEMU (U-Boot, A/B boot.scr, squashfs root) and check it."""

import base64
import bisect
import http.client
import json
import os
import re
import shlex
import ssl
import shutil
import socket
import ssl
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
HTTPS_PORT = 2443
KEY = "/root/.ssh/id_blikvm"
WEB_PASSWORD = "qemu test p4ss: \"quoted\" \\ and spaces"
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
    """QEMU with the card. dhcp=False puts the NIC on an empty hub (no DHCP server, no SSH);
    link=False starts with the NIC link down (see set_link)."""

    def __init__(self, dhcp=True, link=True, pcap=f"{WORK}/net.pcap"):
        self.buf = ""
        self.pos = 0
        self.offsets, self.times = [], []
        self.lock = threading.Lock()
        self.logf = open(f"{WORK}/serial.log", "a", buffering=1)
        self.tsf = open(f"{WORK}/serial-times.log", "a", buffering=1)
        self.qmp_path = f"{WORK}/qmp.sock"
        if os.path.exists(self.qmp_path):
            os.remove(self.qmp_path)
        if dhcp:
            netdev = f"user,id=n0,hostfwd=tcp:127.0.0.1:{SSH_PORT}-:22,hostfwd=tcp:127.0.0.1:{HTTPS_PORT}-:443"
        else:
            netdev = "hubport,id=n0,hubid=0"
        cmd = QEMU_BASE + [
            "-M", "virt", "-bios", f"{QEMU_DIR}/u-boot.bin",
            "-drive", f"if=none,file={CARD},format=raw,id=hd0",
            "-device", "virtio-blk-pci,drive=hd0",
            "-netdev", netdev,
            "-device", "virtio-net-pci,netdev=n0,id=nic0",
            "-object", f"filter-dump,id=f0,netdev=n0,file={pcap}",
            "-device", "virtio-rng-pci",
            "-qmp", f"unix:{self.qmp_path},server=on,wait=off",
            "-serial", "stdio",
        ]
        self.proc = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                     stderr=subprocess.STDOUT)
        threading.Thread(target=self._reader, daemon=True).start()
        self.qmp_f = None
        if not link:
            self.set_link(False)

    def _reader(self):
        while True:
            data = self.proc.stdout.read1(4096)
            if not data:
                break
            now = time.time()
            text = data.decode("utf-8", "replace").replace("\r", "")
            self.logf.write(text)
            self.tsf.write("".join(f"{now:.3f} {l}\n" for l in text.split("\n") if l))
            with self.lock:
                self.offsets.append(len(self.buf))
                self.times.append(now)
                self.buf += text

    def time_at(self, pos):
        """Wall-clock time at which the serial byte before pos arrived."""
        with self.lock:
            i = bisect.bisect_right(self.offsets, max(pos - 1, 0)) - 1
            return self.times[max(i, 0)]

    def qmp(self, cmd, **args):
        if self.qmp_f is None:
            end = time.time() + 30
            while True:
                try:
                    s = socket.socket(socket.AF_UNIX)
                    s.connect(self.qmp_path)
                    break
                except OSError:
                    s.close()
                    if time.time() > end:
                        raise
                    time.sleep(0.05)
            self.qmp_f = s.makefile("rw")
            self.qmp_f.readline()
            self.qmp("qmp_capabilities")
        self.qmp_f.write(json.dumps({"execute": cmd, **({"arguments": args} if args else {})}) + "\n")
        self.qmp_f.flush()
        while True:
            r = json.loads(self.qmp_f.readline())
            if "return" in r or "error" in r:
                return r

    def set_link(self, up):
        r = self.qmp("set_link", name="nic0", up=up)
        if "error" in r:
            raise RuntimeError(f"set_link: {r}")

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
    return ["ssh", *extra, "-p", str(SSH_PORT), "-i", key, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
            "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
            "-o", "LogLevel=ERROR", f"{user}@127.0.0.1"]


def ssh(cmd, user="admin", extra=(), data=None, check_rc=True, timeout=600, key=KEY, env=None):
    # Exit 255 with no answer is sshd's PerSourcePenalties refusing this
    # source after the deliberate failed logins; retry until it lifts.
    end = time.time() + 90
    while True:
        p = subprocess.run(ssh_cmd(user, extra, key) + [cmd], capture_output=True,
                           input=data if data is not None else b"", timeout=timeout, env=env)
        out = p.stdout.decode("utf-8", "replace")
        err = p.stderr.decode("utf-8", "replace")
        if p.returncode != 255 or (out + err).strip() or time.time() > end:
            break
        log(f"ssh refused with no answer, retrying: {cmd!r}")
        time.sleep(3)
    if check_rc and p.returncode != 0:
        raise RuntimeError(f"ssh {cmd!r} failed ({p.returncode}): {out}{err}")
    return p.returncode, out + err


# The admin password. None while the box is in first-run setup, when sudo
# needs no password.
PASSWORD = None


def sudo(cmd, data=None, **kw):
    """Run cmd as root through sudo, giving it the admin password once one is set."""
    q = shlex.quote(cmd)
    if PASSWORD is None:
        return ssh(f"sudo -n sh -c {q}", data=data, **kw)
    return ssh(f"sudo -S -p '' sh -c {q}", data=(PASSWORD + "\n").encode() + (data or b""), **kw)


class Web:
    """A tiny HTTPS client for the blikvmd API. Every request uses a new connection."""

    def __init__(self):
        self.cookie = ""
        self.ctx = ssl.create_default_context()
        self.ctx.check_hostname = False
        self.ctx.verify_mode = ssl.CERT_NONE

    def req(self, method, path, body=None, headers=None, raw=None, timeout=120, conn=None):
        c = conn or http.client.HTTPSConnection("127.0.0.1", HTTPS_PORT, context=self.ctx, timeout=timeout)
        h = {"Host": "127.0.0.1"}
        if self.cookie:
            h["Cookie"] = self.cookie
        data = raw
        if body is not None:
            data = json.dumps(body).encode()
            h["Content-Type"] = "application/json"
        h.update(headers or {})
        try:
            c.request(method, path, body=data, headers=h)
            r = c.getresponse()
            text = r.read().decode("utf-8", "replace")
        except (OSError, http.client.HTTPException) as e:
            if conn is None:
                raise
            return -1, {"error": repr(e)}
        finally:
            if conn is None:
                c.close()
        for k, v in r.getheaders():
            if k.lower() == "set-cookie" and v.startswith("__Host-blikvmd="):
                self.cookie = v.split(";", 1)[0]
        try:
            j = json.loads(text) if text else {}
        except ValueError:
            j = {"raw": text}
        return r.status, j

    def login(self, password):
        return self.req("POST", "/api/login", {"user": "admin", "password": password})


def wait_web(timeout=300):
    end = time.time() + timeout
    while time.time() < end:
        try:
            st, _ = Web().req("GET", "/", timeout=10)
            if st == 200:
                return
        except OSError:
            pass
        time.sleep(3)
    raise TimeoutError("the web UI did not come up")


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


BUNDLE_FILES = ("root.sqfs", "Image", "board.dtb", "SHA256SUMS")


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
    sudo("rm -rf /data/update && mkdir -p /data/update")
    for name in BUNDLE_FILES:
        with open(f"{d}/{name}", "rb") as f:
            sudo(f"cat > /data/update/{name}", data=f.read())


def boot_slot(q, slot):
    m = q.expect(r"A/B: order ([AB] [AB]), A has (\d) attempts, B has (\d)")
    q.expect(rf"A/B: booting slot {slot}")
    return m.groups()


def check_kernel_load(q, slot, what):
    """Follow U-Boot from the kernel load to "Starting kernel" and check that
    the kernel was loaded at a 2 MiB boundary and not moved."""
    m = q.expect(rf"A/B: loading the slot {slot} kernel at 0x([0-9a-f]+)")
    m2 = q.expect(r"Starting kernel")
    with q.lock:
        between = q.buf[m.end():m2.start()]
    addr, secs = int(m.group(1), 16), q.time_at(m2.end()) - q.time_at(m.start())
    check(f"{what}: U-Boot loads {slot}/Image at a 2 MiB boundary and does not move it",
          addr % 0x200000 == 0 and "Moving Image" not in between,
          f"at {addr:#x}, {secs:.2f} s to the kernel start, moved {'Moving Image' in between}")


def prepare():
    os.makedirs("/root/.ssh", mode=0o700, exist_ok=True)
    shutil.copy("/keys/id_blikvm", KEY)
    os.chmod(KEY, 0o600)
    for f in ("card.img", "serial.log", "serial-times.log"):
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
    put_card_key()


def put_card_key():
    """Put the harness public key on the boot partition, as an owner would."""
    pub = sh("ssh-keygen", "-y", "-f", KEY)
    with open(f"{WORK}/authorized_keys", "w") as f:
        f.write("# keys for the QEMU test\n" + pub.strip() + " qemu-harness\n")
    mtools(CARD, "mcopy", "-o", f"{WORK}/authorized_keys", "::/authorized_keys")


def setup_code():
    rc, out = sudo("logread | grep -F 'setup required' | grep -F code= | grep -v COMMAND= | tail -n 1")
    m = re.search(r"code=([A-Z0-9]+)", out)
    return m.group(1) if m else ""


def serial_login(q, password, expect_ok):
    q.send("\r")
    q.expect(r"login: ", timeout=60)
    q.send("admin\r")
    q.expect(r"Password: ", timeout=60)
    q.send(password + "\r")
    m = q.expect(r"(blikvm|kvmtest)\S*:~\$ |Login incorrect", timeout=60)
    if m.group(0) == "Login incorrect":
        return False
    q.send("id\r")
    q.expect(r"uid=\d+\(admin\)", timeout=60)
    q.send("exit\r")
    return True


def web_setup():
    global PASSWORD
    w = Web()
    st, j = w.req("GET", "/api/setup")
    check("the web UI is in setup mode on first boot", st == 200 and j.get("required") is True and j.get("user") == "admin", f"{st} {j}")
    st, j = w.req("GET", "/api/status")
    check("the API refuses everything but setup before setup", st == 503 and j.get("setup") is True, f"{st} {j}")
    code = setup_code()
    st, j = w.req("POST", "/api/setup", {"code": "AAAAA" if code != "AAAAA" else "CCCCC", "user": "admin", "password": WEB_PASSWORD, "confirm": WEB_PASSWORD})
    check("a wrong setup code is refused", st == 401, f"{st} {j}")
    time.sleep(2.5)
    st, j = w.req("POST", "/api/setup", {"code": code, "user": "admin", "password": WEB_PASSWORD, "confirm": WEB_PASSWORD})
    check("setup with the code from the screen sets the password", st == 201, f"{st} {j}")
    PASSWORD = WEB_PASSWORD
    rc, out = ssh("sudo -n true", check_rc=False)
    check("after setup sudo asks for the password", rc != 0 and "password is required" in out, out.strip())
    rc, out = sudo("id -u")
    check("sudo with the admin password gives root", out.strip() == "0", out.strip())
    rc, out = sudo("ls /run/blikvm/sudoers.d; grep -E '^(root|admin):' /etc/shadow; readlink /etc/shadow; stat -c '%U:%G %a' /data/system/shadow")
    check("the admin password is a $6$ hash in /data/system/shadow and root stays locked",
          "admin:$6$" in out and "root:!:" in out and "/data/system/shadow" in out and "root:shadow 640" in out and "nopasswd" not in out,
          out.strip().replace("\n", "; ")[:200])
    st, _ = Web().login("wrong password")
    check("web login with a wrong password is refused", st == 401, str(st))
    st, _ = Web().login(WEB_PASSWORD)
    check("web login with the admin password works", st == 200, str(st))


def first_boot(q):
    log("boot 1: fresh card")
    counts = boot_slot(q, "A")
    check("U-Boot read initial A/B state", counts == ("A B", "3", "3"), str(counts))
    check_kernel_load(q, "A", "first boot")
    m = q.expect(r"\* Bringing up the eth0 link")
    link_at = m.start()
    q.expect(r"First boot: creating the data filesystem")
    q.expect(r"Importing SSH keys from the boot partition")
    q.expect(r"blikvm-slot: slot A confirmed")
    wait_ssh()
    check("the harness key from the boot partition logs in", True, "")
    rc, out = ssh("test ! -e /etc/ssh/authorized_keys && echo nokeys; cat /data/ssh/authorized_keys/admin")
    check("the image has no SSH keys and the card key was imported to /data",
          out.startswith("nokeys") and "qemu-harness" in out, out.strip()[:200])
    rc, out = sudo("mkdir -p /run/t && mount -t vfat -o ro,iocharset=ascii /dev/vda1 /run/t && ls /run/t; umount /run/t", check_rc=False)
    check("the card key file was renamed after the import", "authorized_keys.imported" in out and "authorized_keys\n" not in out, out.replace("\n", " "))

    with q.lock:
        net_at = q.buf.find("* Starting networking", link_at)
    check("the sysinit service brings the eth0 link up before networking starts", 0 <= link_at < net_at, f"{link_at} {net_at}")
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
    rc, out = sudo("netstat -tulpn")
    log("netstat:\n" + out)
    listen = [l for l in out.splitlines() if "LISTEN" in l or l.startswith("udp")]
    tcp_ports = sorted({l.split()[3].rsplit(":", 1)[1] for l in listen if l.startswith("tcp")})
    udp = [l for l in listen if l.startswith("udp")]
    check("only sshd and blikvmd listen on TCP", set(tcp_ports) == {"22", "80", "443"}, str(tcp_ports))
    check("no UDP sockets listen on a well-known port (ntpd is client-only)",
          all(int(l.split()[3].rsplit(':', 1)[1]) > 1023 or ":68 " in l for l in udp), str(udp))
    rc, out = ssh("rc-service blikvmd status; rc-service blikvm-helper status; stat -c '%F %U:%G %a' /run/blikvm/helper.sock", check_rc=False)
    check("blikvmd and its root helper are started, the helper socket is root:blikvmd 660",
          out.count("started") == 2 and "socket root:blikvmd 660" in out, out.strip().replace("\n", "; "))
    check_cert_names_address()
    check_rootless()
    rc, out = sudo("logread | grep blikvmd", check_rc=False)
    check("blikvmd waits for setup before serving the UI", "no password is set" in out and "code=" in out, out.strip()[-300:])
    check("blikvmd output is logged as daemon.info, not daemon.err",
          "daemon.info blikvmd" in out and "daemon.err blikvmd" not in out, "")
    rc, out = ssh("/usr/sbin/blikvmd version; sed -n 's/^BUILD_ID=//p' /etc/blikvm-release")
    lines = out.split()
    check("blikvmd reports the image build ID as its version",
          len(lines) >= 2 and lines[-1] != "dev" and lines[-1] in lines[0], out.strip().replace("\n", "; "))
    rc, out = ssh("sudo -n id -u; sudo -n ls /run/blikvm/sudoers.d", check_rc=False)
    check("before setup sudo needs no password", out.split()[:2] == ["0", "nopasswd"], out.strip())
    rc, out = sudo("grep -E '^(root|admin):' /etc/shadow")
    check("before setup root and admin are locked", "root:!:" in out and "admin:*:" in out, out.strip())
    check("the serial console refuses admin before setup", not serial_login(q, "anything", False), "")

    web_setup()
    check("the serial console logs in as admin with the password", serial_login(q, PASSWORD, True), "")

    rc, out = sudo("blikvm-slot status")
    log(out)
    check("slot A confirmed with 3 attempts", "booted slot:   A" in out and "A attempts:    3" in out, "")
    rc, out = ssh("true", extra=("-o", "PubkeyAuthentication=no", "-o", "PreferredAuthentications=password,keyboard-interactive"), check_rc=False)
    check("password login is refused", rc != 0 and "Permission denied (publickey)" in out, out.strip())
    wait_ssh()
    rc, out = ssh("true", user="root", check_rc=False)
    check("root login with a valid key is refused", rc != 0 and "Permission denied" in out, out.strip())
    data_key = f"{WORK}/id_data"
    for f in (data_key, data_key + ".pub"):
        if os.path.exists(f):
            os.remove(f)
    sh("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", data_key)
    wait_ssh()
    rc, out = ssh("true", key=data_key, check_rc=False)
    check("an unknown key is refused", rc != 0 and "Permission denied" in out, out.strip())
    wait_ssh()
    with open(data_key + ".pub", "rb") as f:
        sudo("cat >> /data/ssh/authorized_keys/admin", data=f.read())
    rc, out = ssh("id -un", key=data_key, check_rc=False)
    check("a key added in /data/ssh/authorized_keys works", rc == 0 and out.strip() == "admin", out.strip())
    rc, out = ssh("hostname; cat /etc/resolv.conf; ls -l /etc/resolv.conf; cat /etc/hosts")
    log(out)
    check("hostname and resolv.conf set up", out.startswith("blikvm") and "nameserver" in out, "")
    rc, out = sudo("sysctl kernel.kptr_restrict kernel.dmesg_restrict net.ipv4.conf.all.accept_redirects user.max_user_namespaces")
    check("hardening sysctls applied", "kernel.kptr_restrict = 2" in out and "user.max_user_namespaces = 0" in out, out.strip().replace("\n", "; "))
    rc, out = ssh("logread | tail -n 5")
    check("syslog keeps a RAM log readable with logread", rc == 0 and out.strip(), "")

    sudo("echo persist-123 > /data/persist-test")
    rc, out = ssh("cat /data/dhcp/eth0.ip", check_rc=False)
    check("the DHCP lease address is saved on /data", out.strip() == "10.0.2.15", out.strip())
    global DHCP_MARK
    DHCP_MARK = check_dhcp_first_boot()
    return host_key()


def check_cert_names_address():
    pem = None
    end = time.time() + 120
    while pem is None and time.time() < end:
        try:
            pem = ssl.get_server_certificate(("127.0.0.1", HTTPS_PORT), timeout=10)
        except OSError:
            time.sleep(1)
    names = []
    if pem:
        path = f"{WORK}/cert.pem"
        with open(path, "w") as f:
            f.write(pem)
        names = [v for _, v in ssl._ssl._test_decode_cert(path).get("subjectAltName", ())]
    check("the self-signed certificate created on first boot names the DHCP address",
          "10.0.2.15" in names, str(names))


def check_rootless():
    rc, out = sudo("pid=$(cat /run/blikvmd.pid); child=$(pgrep -P $pid | head -n 1); "
                   "grep -E '^(Uid|Gid|CapInh|CapPrm|CapEff|CapAmb|NoNewPrivs):' /proc/$child/status; id -u blikvmd")
    st = dict(l.split(":", 1) for l in out.splitlines() if ":" in l)
    uid = out.split()[-1]
    check("blikvmd runs as the blikvmd user, not root",
          st.get("Uid", "").split() == [uid] * 4 and uid != "0", st.get("Uid", "").strip())
    caps = {k: st.get(k, "").strip() for k in ("CapPrm", "CapEff", "CapAmb")}
    check("blikvmd has only CAP_NET_BIND_SERVICE (permitted, effective, ambient)",
          set(caps.values()) == {"0000000000000400"}, str(caps))
    check("blikvmd runs with no_new_privs", st.get("NoNewPrivs", "").strip() == "1", st.get("NoNewPrivs", ""))
    rc, out = sudo("netstat -tlnp | grep blikvmd")
    ports = sorted({l.split()[3].rsplit(":", 1)[1] for l in out.splitlines()})
    check("blikvmd without root still listens on 80 and 443", ports == ["443", "80"], str(ports))
    rc, out = sudo("stat -c '%U:%G %a' /data/blikvmd; find /data/blikvmd ! -user blikvmd | wc -l")
    check("the blikvmd state dir is blikvmd:blikvmd 0700 and owns all its files",
          out.split() == ["blikvmd:blikvmd", "700", "0"], out.strip().replace("\n", "; "))
    rc, out = ssh("if [ -e /dev/sun50i-ve ]; then stat -c '%U:%G %a' /dev/sun50i-ve; else echo absent; fi")
    check("the video engine node is root:blikvmd 660 when it exists",
          out.strip() in ("absent", "root:blikvmd 660"), out.strip())
    rc, out = ssh("cat /proc/sys/kernel/hotplug; rc-service blikvmd-prepare status; rc-service blikvmd-gadget status")
    check("mdev is the hotplug helper and blikvmd-prepare and blikvmd-gadget ran", out.startswith("/sbin/mdev") and out.count("started") == 2,
          out.strip().replace("\n", "; "))
    rc, out = ssh("stat -c '%F %U:%G %a' /run/blikvm/reboot; rc-service blikvm-reboot status")
    check("the reboot FIFO is root:blikvmd 620 and its helper runs",
          out.startswith("fifo root:blikvmd 620") and "started" in out, out.strip().replace("\n", "; "))
    rc, out = ssh("printf reboot > /run/blikvm/reboot", check_rc=False)
    check("another user cannot send a reboot request", rc != 0 and "Permission denied" in out, out.strip())
    rc, out = sudo("sudo -u nobody sh -c 'printf reboot > /run/blikvm/reboot'", check_rc=False)
    check("user nobody cannot send a reboot request either", rc != 0 and "Permission denied" in out, out.strip())
    rc, out = sudo("sudo -u blikvmd test -w /run/blikvm/reboot && echo writable")
    check("the blikvmd user can reach the reboot helper", out.strip() == "writable", out.strip())


def reboot_via_helper(q):
    log("reboot through the blikvmd reboot helper")
    global REBOOT_T0, REBOOT_MARK, REBOOT_PROBE
    REBOOT_MARK, REBOOT_T0 = q.mark(), time.time()
    sudo("sudo -u blikvmd sh -c 'printf \"reboot\\n\" > /run/blikvm/reboot'", check_rc=False)
    q.expect(r"U-Boot 20\d\d", timeout=300)
    REBOOT_PROBE = Probe()
    global STARTUP_PROBE
    STARTUP_PROBE = StartupProbe()
    check("a request from the blikvmd user reboots through the helper", True, "")


def reboot(q):
    sudo("reboot", check_rc=False)


SHUTDOWN_EVENTS = [
    ("first service stops", r"\* Stopping "),
    ("blikvmd stopped", r"\* Stopping blikvmd \.\.\.[^\n]*\n(?:[^\n]*\n)*?[^\n]*(?:\[ (?:ok|!!) \]|ERROR: blikvmd)"),
    ("/data unmounted", r"Unmounting /data \.\.\. \["),
    ("killprocs done", r"Killing remaining processes \.\.\. \["),
    ("root read-only", r"Remounting / read only \.\.\. \["),
    ("init kills the rest", r"The system is going down NOW"),
    ("reboot syscall", r"Requesting system \w+"),
    ("U-Boot", r"U-Boot 20\d\d"),
]

BOOT_EVENTS = [
    ("U-Boot", r"U-Boot 20\d\d"),
    ("kernel", r"Starting kernel"),
    ("OpenRC", r"OpenRC [\d.]+ is starting up"),
    ("eth0 link up", r"\* Bringing up the eth0 link \.\.\. \["),
    ("/data checked", r"Checking /dev/vda4 \.\.\. \["),
    ("/data mounted", r"Mounting /dev/vda4 on /data \.\.\. \["),
    ("networking starts", r"\* Starting networking"),
    ("networking done", r"eth0 \.\.\.(?:[^\n]*\n)*?[^\n]*\[ (?:ok|!!) \]"),
    ("default runlevel", r"\* Starting blikvm-reboot"),
    ("blikvmd started", r"\* Starting blikvmd \.\.\. \[ ok \]"),
    ("gadget-up done", r"Setting up the USB gadget for blikvmd \.\.\.(?:[^\n]*\n)*?[^\n]*\[ (?:ok|!!) \]"),
    ("sshd started", r"\* Starting sshd \.\.\. \[ ok \]"),
    ("slot confirmed", r"slot [AB] confirmed"),
]


def timeline(q, start, events):
    """Find the first event on the serial log after start, then each other
    event after the first; return {name: wall-clock time}."""
    with q.lock:
        buf = q.buf
    out, pos, anchored = {}, start, False
    for name, rx in events:
        m = re.compile(rx).search(buf, pos)
        if m:
            out[name] = q.time_at(m.end())
            if not anchored:
                pos, anchored = m.start(), True
    return out


def port_ready(port, tls=False):
    """True when the guest really accepts on the forwarded port (slirp accepts on the host side)."""
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=2) as s:
            s.settimeout(2)
            if tls:
                ctx = ssl.create_default_context()
                ctx.check_hostname = False
                ctx.verify_mode = ssl.CERT_NONE
                with ctx.wrap_socket(s):
                    return True
            return s.recv(8).startswith(b"SSH-")
    except OSError:
        return False


class Probe:
    """Record when SSH and HTTPS first answer, polling every 0.1 s from now on."""

    def __init__(self, timeout=BOOT_TIMEOUT):
        self.ssh = self.https = None
        self.end = time.time() + timeout
        self.t = threading.Thread(target=self._run, daemon=True)
        self.t.start()

    def _run(self):
        while time.time() < self.end and (self.ssh is None or self.https is None):
            if self.ssh is None and port_ready(SSH_PORT):
                self.ssh = time.time()
            if self.https is None and port_ready(HTTPS_PORT, tls=True):
                self.https = time.time()
            time.sleep(0.1)

    def wait(self):
        self.t.join()


class StartupProbe:
    """Log in as soon as HTTPS answers and record the hardware startup
    states from /api/status: the first answer, and when no part is still
    starting."""

    def __init__(self, timeout=BOOT_TIMEOUT):
        self.first = self.first_parts = self.settled = None
        self.parts = []
        self.end = time.time() + timeout
        self.t = threading.Thread(target=self._run, daemon=True)
        self.t.start()

    def _run(self):
        w = None
        while time.time() < self.end and self.settled is None:
            try:
                if w is None:
                    w = Web()
                    if w.login(PASSWORD)[0] != 200:
                        w = None
                if w is not None:
                    st, j = w.req("GET", "/api/status", timeout=5)
                    if st == 200:
                        self.parts = j.get("startup") or []
                        if self.first is None:
                            self.first, self.first_parts = time.time(), self.parts
                        if not any(p.get("state") == "starting" for p in self.parts):
                            self.settled = time.time()
                    elif st == 401:
                        w = None
            except (OSError, http.client.HTTPException):
                w = None
            time.sleep(0.2)

    def wait(self):
        self.t.join()


TIMINGS = []


def report(title, t0, times):
    lines = [f"{title}:"]
    for name, t in sorted(times.items(), key=lambda kv: kv[1]):
        lines.append(f"  {t - t0:7.2f} s  {name}")
    TIMINGS.append("\n".join(lines))
    log("timing " + "\n".join(lines))


def pcap_frames(path):
    """The frames in a capture."""
    import struct
    with open(path, "rb") as f:
        data = f.read()
    pos, out = 24, []
    while pos + 16 <= len(data):
        incl = struct.unpack_from("<I", data, pos + 8)[0]
        if pos + 16 + incl > len(data):
            break
        out.append(data[pos + 16:pos + 16 + incl])
        pos += 16 + incl
    return out


def first_packet_time(path):
    """pcap time of the first frame in the capture."""
    import struct
    with open(path, "rb") as f:
        data = f.read(40)
    if len(data) < 40:
        return None
    sec, usec = struct.unpack_from("<II", data, 24)
    return sec + usec / 1e6


def dhcp_server_times(path, msgtype, after=0.0):
    """pcap times of DHCP packets of msgtype sent by the server (port 67 to 68).
    QEMU's filter-dump time is guest virtual time plus a whole-second start time,
    so compare it only with other times from the same capture."""
    import struct
    with open(path, "rb") as f:
        data = f.read()
    pos, out = 24, []
    while pos + 16 <= len(data):
        sec, usec, incl = struct.unpack_from("<III", data, pos)
        frame = data[pos + 16:pos + 16 + incl]
        pos += 16 + incl
        t = sec + usec / 1e6
        if t < after or len(frame) < 42 or frame[12:14] != b"\x08\x00" or frame[23] != 17:
            continue
        udp = 14 + (frame[14] & 0x0F) * 4
        if struct.unpack_from(">HH", frame, udp) != (67, 68):
            continue
        bootp = frame[udp + 8:]
        i = 240
        while i + 1 < len(bootp) and bootp[i] != 255:
            if bootp[i] == 0:
                i += 1
                continue
            if bootp[i] == 53 and bootp[i + 2] == msgtype:
                out.append(t)
            i += 2 + bootp[i + 1]
    return out


def udp_times(path, dport):
    """pcap times of UDP packets sent to dport."""
    import struct
    with open(path, "rb") as f:
        data = f.read()
    pos, out = 24, []
    while pos + 16 <= len(data):
        sec, usec, incl = struct.unpack_from("<III", data, pos)
        frame = data[pos + 16:pos + 16 + incl]
        pos += 16 + incl
        if len(frame) < 42 or frame[12:14] != b"\x08\x00" or frame[23] != 17:
            continue
        udp = 14 + (frame[14] & 0x0F) * 4
        if struct.unpack_from(">H", frame, udp + 2)[0] == dport:
            out.append(sec + usec / 1e6)
    return out


def serial_cmd(q, cmd, timeout=120):
    """Run cmd on the serial console, logging in as admin first, and return its output."""
    q.send("\r")
    m = q.expect(r"login: |blikvm:~\$ ", timeout=timeout)
    if m.group(0) == "login: ":
        q.send("admin\r")
        q.expect(r"Password: ", timeout=timeout)
        q.send(PASSWORD + "\r")
        q.expect(r"blikvm:~\$ ", timeout=timeout)
    q.send(f"echo __B''EGIN; {cmd}; echo __E''ND\r")
    m = q.expect(r"__BEGIN\n([\s\S]*?)__END", timeout=timeout)
    return m.group(1)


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
    REBOOT_PROBE.wait()
    shut = timeline(q, REBOOT_MARK, SHUTDOWN_EVENTS)
    report("shutdown (reboot request at 0)", REBOOT_T0, shut)
    gap = shut.get("U-Boot", 1e9) - shut.get("root read-only", 0)
    check("the reboot follows the read-only remount without busybox init's pauses", gap < 1.0, f"{gap:.2f} s")
    boot = timeline(q, REBOOT_MARK, BOOT_EVENTS)
    if REBOOT_PROBE.ssh:
        boot["SSH answers"] = REBOOT_PROBE.ssh
    if REBOOT_PROBE.https:
        boot["HTTPS answers"] = REBOOT_PROBE.https
    STARTUP_PROBE.wait()
    sp = STARTUP_PROBE
    if sp.first:
        boot["first /api/status"] = sp.first
    if sp.settled:
        boot["hardware settled"] = sp.settled
    if "U-Boot" in boot:
        report("boot 2 (U-Boot at 0)", boot["U-Boot"], boot)
    check("after a reboot SSH and HTTPS both answer", REBOOT_PROBE.ssh and REBOOT_PROBE.https, "")
    starting = [p["name"] for p in sp.first_parts or [] if p.get("state") == "starting"]
    check("blikvmd answers HTTPS and /api/status while the hardware is still starting",
          REBOOT_PROBE.https and sp.first and sp.settled and REBOOT_PROBE.https < sp.settled and "usb" in starting,
          f"starting at the first status: {starting}; then {sp.parts}")
    final = {p["name"]: p.get("state") for p in sp.parts}
    check("without a USB device controller, ATX lines or a screen, those parts end up unavailable, not stuck starting",
          final.get("usb") == "unavailable" and "starting" not in final.values(), str(sp.parts))
    check_dhcp_after_reboot(*DHCP_MARK)
    rc, out = ssh("cat /data/persist-test")
    check("/data content survives a reboot", out.strip() == "persist-123", out.strip())
    key2 = host_key()
    check("SSH host key survives a reboot", key1 and key1 == key2, key2[:20])
    rc, out = sudo("ls -l /data/ssh/")
    log(out)
    return key2


def gen_key(name):
    path = f"{WORK}/{name}"
    for f in (path, path + ".pub"):
        if os.path.exists(f):
            os.remove(f)
    sh("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", name, "-f", path)
    with open(path + ".pub") as f:
        return path, f.read().strip()


def password_ssh(password, cmd="id -un"):
    askpass = f"{WORK}/askpass.sh"
    with open(askpass, "w") as f:
        f.write("#!/bin/sh\nprintf '%s\\n' \"$QEMU_PW\"\n")
    os.chmod(askpass, 0o700)
    env = dict(os.environ, SSH_ASKPASS=askpass, SSH_ASKPASS_REQUIRE="force", DISPLAY=":0", QEMU_PW=password)
    extra = ("-o", "BatchMode=no", "-o", "PubkeyAuthentication=no", "-o", "PreferredAuthentications=password",
             "-o", "NumberOfPasswordPrompts=1")
    return ssh(cmd, extra=extra, check_rc=False, env=env, key="/dev/null")


def settings_get(w):
    st, j = w.req("GET", "/api/settings")
    if st != 200:
        raise RuntimeError(f"GET /api/settings: {st} {j}")
    return j


def settings_checks(q):
    global PASSWORD
    log("settings through the web API")
    w = Web()
    st, _ = w.login(PASSWORD)
    check("login for the settings checks", st == 200, str(st))
    j = settings_get(w)
    check("GET /api/settings shows the defaults and the keys", j["settings"]["network"]["mode"] == "dhcp" and len(j["ssh_keys"]) >= 2 and j["admin_user"] == "admin",
          json.dumps(j)[:300])
    st, _ = w.req("PUT", "/api/settings/region", {"region": "DE"}, headers={"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"})
    check("settings refuse a cross-site request", st == 403, str(st))
    st, _ = Web().req("GET", "/api/settings")
    check("settings refuse a request without a session", st == 401, str(st))

    api_key, pub = gen_key("api-key")
    st, _ = w.req("POST", "/api/settings/ssh/keys", {"key": pub, "current_password": "not the password"})
    check("adding an SSH key needs the current password", st == 403, str(st))
    st, _ = w.req("POST", "/api/settings/ssh/keys", {"key": "command=\"/bin/sh\" " + pub, "current_password": PASSWORD})
    check("a key with options is refused", st == 400, str(st))
    st, j = w.req("POST", "/api/settings/ssh/keys", {"key": pub, "current_password": PASSWORD})
    check("an SSH key added through the API is accepted", st == 200, f"{st} {j}")
    wait_ssh()
    rc, out = ssh("id -un", key=api_key, check_rc=False)
    check("the key added through the API logs in", rc == 0 and out.strip() == "admin", out.strip())
    fp = sh("ssh-keygen", "-l", "-E", "sha256", "-f", api_key + ".pub").split()[1]
    keys = settings_get(w)["ssh_keys"]
    mine = [k for k in keys if k["comment"] == "api-key"]
    check("the key list shows the fingerprint and comment", mine and mine[0]["fingerprint"] == fp and mine[0]["type"] == "ssh-ed25519", str(mine))
    st, _ = w.req("POST", "/api/settings/ssh/keys/remove", {"fingerprint": fp, "current_password": PASSWORD})
    check("removing the key through the API works", st == 200, str(st))
    rc, out = ssh("true", key=api_key, check_rc=False)
    check("the removed key is refused", rc != 0 and "Permission denied" in out, out.strip())
    wait_ssh()

    ssid = 'Café "net" }\nnetwork={'
    wpw = 'p@ss "w0rd" \\ } x'
    st, j = w.req("PUT", "/api/settings/wifi", {"wifi": {"enabled": True, "ssid": ssid, "security": "wpa2-wpa3", "hidden": True}, "passphrase": wpw})
    check("Wi-Fi settings are accepted", st == 200, f"{st} {j}")
    st, _ = w.req("PUT", "/api/settings/wifi", {"wifi": {"enabled": True, "ssid": "x", "security": "wpa2"}, "passphrase": "short"})
    check("a short Wi-Fi passphrase is refused", st == 400, str(st))
    st, _ = w.req("PUT", "/api/settings/region", {"region": "XX"})
    check("an unknown region is refused", st == 400, str(st))
    st, _ = w.req("PUT", "/api/settings/region", {"region": "DE"})
    check("region DE is accepted", st == 200, str(st))
    time.sleep(2)
    rc, conf = sudo("cat /run/blikvm/wpa_supplicant.conf; stat -c 'mode=%a %U' /run/blikvm/wpa_supplicant.conf")
    log("rendered wpa_supplicant.conf:\n" + conf)
    check("the Wi-Fi config has the SSID as hex, the quoted SAE password, the region, mode 600",
          f"ssid={ssid.encode().hex()}\n" in conf and f'sae_password="{wpw}"' in conf and "country=DE" in conf
          and "scan_ssid=1" in conf and re.search(r"psk=[0-9a-f]{64}\n", conf) and "mode=600 root" in conf, "")
    rc, out = sudo("wpa_supplicant -c /run/blikvm/wpa_supplicant.conf -i qemu-nowifi0 -D nl80211 2>&1; true")
    log("wpa_supplicant: " + out.strip().replace("\n", "; "))
    check("wpa_supplicant parses the rendered config", "Successfully initialized wpa_supplicant" in out and "parse" not in out.lower() and "Line " not in out,
          out.strip().replace("\n", "; ")[:300])
    rc, out = sudo("logread | grep blikvm-helper | grep -v COMMAND= | grep -E 'reg set|region changed'")
    check("the helper ran iw reg set DE (QEMU has no cfg80211, so it fails here)", "reg set DE" in out, out.strip().replace("\n", "; ")[-300:])

    st, _ = w.req("PUT", "/api/settings/ssh", {"ssh": {"password_login": True}, "current_password": "wrong"})
    check("SSH settings need the current password", st == 403, str(st))
    time.sleep(1.2)
    rc, out = password_ssh(PASSWORD)
    check("SSH password login is off by default", rc != 0, out.strip())
    wait_ssh()
    st, _ = w.req("PUT", "/api/settings/ssh", {"ssh": {"password_login": True}, "current_password": PASSWORD})
    check("turning on SSH password login is accepted", st == 200, str(st))
    time.sleep(3)
    rc, out = password_ssh(PASSWORD)
    check("SSH password login works when turned on", rc == 0 and out.strip() == "admin", out.strip())
    check("the settings report password login on (the UI shows a warning chip)", settings_get(w)["settings"]["ssh"].get("password_login") is True, "")
    st, _ = w.req("PUT", "/api/settings/ssh", {"ssh": {"disabled": True}, "current_password": PASSWORD})
    check("turning SSH off is accepted", st == 200, str(st))
    time.sleep(3)
    rc, out = ssh("true", check_rc=False, timeout=30)
    check("with SSH off, port 22 does not answer from the network", rc != 0 and "Permission denied" not in out, out.strip())
    rc, out = password_ssh(PASSWORD)
    check("with SSH off, password login is gone too", rc != 0, out.strip())
    st, _ = w.req("PUT", "/api/settings/ssh", {"ssh": {}, "current_password": PASSWORD})
    check("turning SSH back on (keys only) is accepted", st == 200, str(st))
    wait_ssh()
    rc, out = sudo("netstat -tlnp | grep sshd; cat /run/blikvm/sshd.conf 2>&1", check_rc=False)
    check("sshd listens on all addresses again with keys only", ":::22" in out or "0.0.0.0:22" in out, out.strip().replace("\n", "; "))

    pid1 = ssh("cat /run/blikvmd.pid")[1].strip()
    st, j = w.req("PUT", "/api/settings/device", {"device": {"screen_timeout": 60, "screen_brightness": 50, "relative_mouse": True}})
    check("device settings are accepted and need a gadget restart", st == 200 and j.get("gadget") is True, f"{st} {j}")
    time.sleep(8)
    wait_web()
    rc, out = ssh("cat /run/blikvmd.pid; rc-service blikvmd status", check_rc=False)
    check("blikvmd restarted for the device settings", "started" in out and out.split()[0] != pid1, out.strip().replace("\n", "; "))
    st, _ = w.req("PUT", "/api/settings/device", {"device": {}})
    time.sleep(8)
    wait_web()
    w = Web()
    w.login(PASSWORD)

    log("network: a change that is not confirmed reverts")
    st, j = w.req("PUT", "/api/settings/network", {"network": {"mode": "static", "address": "10.0.2.99", "prefix": 24, "gateway": "10.0.2.2", "dns": ["10.0.2.3"]}, "timeout": 30})
    check("a static address change is accepted with a 30 s window", st == 200 and j.get("deadline"), f"{st} {j}")
    time.sleep(5)
    rc, out = ssh("true", check_rc=False, timeout=20)
    check("the box is unreachable on the old address after the change", rc != 0, out.strip())
    time.sleep(35)
    wait_ssh(timeout=120)
    rc, out = sudo("cat /data/system/settings.yaml; ls /data/system; ip -4 addr show dev eth0; logread | grep 'not confirmed in time'")
    check("the unconfirmed change reverted to DHCP by itself", "mode: dhcp" in out and "network-pending" not in out
          and "10.0.2.15/24" in out and "not confirmed in time" in out, out.strip().replace("\n", "; ")[-400:])

    log("network: a confirmed static change persists")
    w = Web()
    w.login(PASSWORD)
    old = http.client.HTTPSConnection("127.0.0.1", HTTPS_PORT, context=w.ctx, timeout=60)
    st, j = w.req("PUT", "/api/settings/network", {"network": {"hostname": "kvmtest", "mode": "static", "address": "10.0.2.15", "prefix": 24, "gateway": "10.0.2.2", "dns": ["10.0.2.3"], "ntp": ["10.0.2.2"]}, "timeout": 60}, conn=old)
    check("a static change to the same address is accepted", st == 200, f"{st} {j}")
    time.sleep(6)
    st, j = w.req("POST", "/api/settings/network/confirm", {}, conn=old)
    check("confirming on a connection opened before the change is refused", st in (409, -1), f"{st} {j}")
    old.close()
    st, j = w.req("POST", "/api/settings/network/confirm", {})
    check("confirming on a new connection keeps the change", st == 200, f"{st} {j}")
    wait_ssh()
    rc, out = sudo("hostname; ip -4 addr show dev eth0; cat /etc/resolv.conf; ps -o args | grep '[n]tpd'; ls /data/system; ps -o args | grep -q '^/sbin/udhcpc .*-i eth0' || echo no-udhcpc")
    check("the static setup is live: host name, address, DNS, NTP, no DHCP client",
          out.startswith("kvmtest") and "10.0.2.15/24" in out and "nameserver 10.0.2.3" in out and "-p 10.0.2.2" in out
          and "network-pending" not in out and "no-udhcpc" in out, out.strip().replace("\n", "; "))
    rc, out = sudo("sudo -n true 2>&1; true")
    check("sudo prints no host name warnings after a host name change", "resolve" not in out, out.strip())
    reboot(q)
    boot_slot(q, "A")
    q.expect(r"blikvm-slot: slot A confirmed")
    wait_ssh()
    rc, out = sudo("hostname; ip -4 addr show dev eth0; cat /etc/resolv.conf; ps -o args | grep -q '^/sbin/udhcpc .*-i eth0' || echo no-udhcpc")
    check("the static setup and host name persist across a reboot",
          out.startswith("kvmtest") and "10.0.2.15/24" in out and "nameserver 10.0.2.3" in out and "no-udhcpc" in out, out.strip().replace("\n", "; "))
    wait_web()
    w = Web()
    w.login(PASSWORD)
    st, j = w.req("PUT", "/api/settings/network", {"network": {"mode": "dhcp"}, "timeout": 60})
    time.sleep(8)
    st2, j2 = w.req("POST", "/api/settings/network/confirm", {})
    check("going back to DHCP is accepted and confirmed", st == 200 and st2 == 200, f"{st} {j} {st2} {j2}")
    wait_ssh()
    rc, out = sudo("hostname; ps -o args | grep -q '^/sbin/udhcpc .*-i eth0' >/dev/null && echo dhcp-running")
    check("DHCP and the default host name are back", out.startswith("blikvm") and "dhcp-running" in out, out.strip().replace("\n", "; "))

    log("password change")
    new_pw = "second qemu password"
    st, j = w.req("POST", "/api/settings/password", {"current_password": "wrong", "new_password": new_pw, "confirm": new_pw})
    check("changing the password needs the current one", st == 403, str(st))
    time.sleep(1.2)
    st, j = w.req("POST", "/api/settings/password", {"current_password": PASSWORD, "new_password": new_pw, "confirm": new_pw})
    check("the password change is accepted", st == 200 and j.get("user") == "admin", f"{st} {j}")
    if st == 200:
        old_pw, PASSWORD = PASSWORD, new_pw
        time.sleep(1.2)
        check("web login with the old password is refused", Web().login(old_pw)[0] == 401, "")
        time.sleep(1.2)
        check("web login with the new password works", Web().login(new_pw)[0] == 200, "")
        rc, out = sudo("id -u")
        check("sudo takes the new password", out.strip() == "0", out.strip())


def reboot_to_a(q):
    reboot(q)
    boot_slot(q, "A")
    q.expect(r"blikvm-slot: slot A confirmed")
    wait_ssh()
    wait_web()


def put_file(path, text, mode="600", owner="root:root"):
    sudo(f"cat > {path}.tmp && chown {owner} {path}.tmp && chmod {mode} {path}.tmp && mv {path}.tmp {path}", data=text.encode())


def settings_file_checks(q):
    log("settings files: YAML, the conversion of JSON files at boot, strict keys, the override file")
    rc, out = ssh("ls -a /etc/blikvmd 2>&1; find / -xdev \\( -name '*.toml' -o -name 'config.example*' \\) 2>/dev/null; echo end")
    check("the image has no config.toml and no /etc/blikvmd", "No such file" in out and out.strip().endswith("end")
          and ".toml" not in out, out.strip().replace("\n", "; "))
    rc, out = sudo("stat -c '%n %U:%G %a' /data/system/settings.yaml /data/system/secrets.yaml; ls /data/system; head -n 1 /data/system/settings.yaml")
    check("settings and secrets are stored as YAML (settings root:blikvmd 640, secrets root 600), no JSON files",
          "/data/system/settings.yaml root:blikvmd 640" in out and "/data/system/secrets.yaml root:root 600" in out
          and ".json" not in out and "version: 1" in out, out.strip().replace("\n", "; "))

    w = Web()
    w.login(PASSWORD)
    settings = settings_get(w)["settings"]
    settings["device"]["screen_brightness"] = 42
    put_file("/data/system/settings.json", json.dumps(settings), "640", "root:blikvmd")
    put_file("/data/system/secrets.json", json.dumps({"wifi_passphrase": "converted secret 42"}))
    sudo("rm /data/system/settings.yaml /data/system/secrets.yaml")
    mark = q.mark()
    reboot_to_a(q)
    rc, out = sudo("ls /data/system; stat -c '%n %U:%G %a' /data/system/settings.yaml /data/system/secrets.yaml; "
                   "grep -c 'screen_brightness: 42' /data/system/settings.yaml; grep -c 'converted secret 42' /data/system/secrets.yaml")
    serial = q.buf[mark:]
    check("JSON settings and secrets are converted to YAML at boot and the JSON files removed",
          ".json" not in out.split("/data/system/settings.yaml root")[0] and "/data/system/settings.yaml root:blikvmd 640" in out
          and "/data/system/secrets.yaml root:root 600" in out and out.split()[-2:] == ["1", "1"]
          and "converted a JSON settings file to YAML" in serial, out.strip().replace("\n", "; "))
    w = Web()
    w.login(PASSWORD)
    check("the converted settings are in effect", settings_get(w)["settings"]["device"].get("screen_brightness") == 42, "")
    good = sudo("cat /data/system/settings.yaml")[1]

    put_file("/data/system/settings.yaml", good.replace("device:\n", "device:\n  bogus_key: 1\n", 1), "640", "root:blikvmd")
    mark = q.mark()
    reboot_to_a(q)
    serial = q.buf[mark:]
    rc, out = sudo("logread | grep blikvmd | grep -F 'ignoring the saved device and advanced settings'; rc-service blikvmd status; hostname")
    check("an unknown key in settings.yaml is logged by name at boot and by blikvmd, and the box boots with the defaults",
          re.search(r"settings are unreadable, using the defaults.*bogus_key", serial) and "bogus_key" in out and "started" in out
          and out.strip().endswith("blikvm"), out.strip().replace("\n", "; ")[-400:])
    w = Web()
    w.login(PASSWORD)
    j = settings_get(w)
    check("the Settings page reports the unknown key", any("bogus_key" in e for e in j.get("errors") or []), str(j.get("errors")))
    put_file("/data/system/settings.yaml", good, "640", "root:blikvmd")

    rc, out = sudo("logread | grep -E 'blikvmd|blikvm-helper|blikvm-system' | grep -c \"$(printf '\\033')\" ; "
                   "for p in $(pidof blikvmd); do tr '\\0' '\\n' < /proc/$p/environ | grep -qx NO_COLOR=1 && echo nocolor || echo color; done",
                   check_rc=False)
    lines = out.split()
    boot_lines = [l for l in serial.splitlines() if "settings are unreadable" in l]
    check("blikvmd logs (syslog and the boot console) have no ANSI escape codes and its processes run with NO_COLOR=1",
          lines[:1] == ["0"] and len(lines) >= 3 and set(lines[1:]) == {"nocolor"} and boot_lines and not any("\x1b" in l for l in boot_lines),
          out.strip().replace("\n", "; "))

    put_file("/data/system/blikvmd-override.yaml", 'server:\n  http-redirect: ""\n', "644")
    rc, out = sudo("rc-service blikvmd restart", check_rc=False)
    check("rc-service restarts blikvmd although atx-release fails without ATX lines", rc == 0 and "failed to stop" not in out, out.strip()[-300:])
    wait_web()
    rc, out = sudo("netstat -tlnp | grep blikvmd", check_rc=False)
    check("the override file turns the HTTP redirect off", ":80 " not in out and ":443 " in out, out.strip().replace("\n", "; "))
    put_file("/data/system/blikvmd-override.yaml", "video:\n  fsp: 20\n", "644")
    sudo("rc-service blikvmd restart", check_rc=False)
    time.sleep(6)
    rc, out = sudo("logread | grep blikvmd | grep -v COMMAND= | grep -F 'unknown field' | tail -n 1")
    check("an unknown key in the override file stops blikvmd with the key named",
          "blikvmd-override.yaml" in out and "fsp" in out, out.strip())
    sudo("rm /data/system/blikvmd-override.yaml; rc-service blikvmd restart", check_rc=False)
    wait_web()
    rc, out = sudo("netstat -tlnp | grep blikvmd")
    check("without the override file blikvmd listens on 80 and 443 again", ":80 " in out and ":443 " in out, out.strip().replace("\n", "; "))


def update_to_b(q, key):
    log("update: install a new image into slot B")
    d = make_bundle("good", "qemu-test-B")
    import tarfile
    tar = f"{WORK}/update.tar"
    with tarfile.open(tar, "w", format=tarfile.USTAR_FORMAT) as t:
        for name in BUNDLE_FILES:
            t.add(f"{d}/{name}", arcname=name)
    with open(tar, "rb") as f:
        body = f.read()
    w = Web()
    w.login(PASSWORD)
    pw64 = base64.b64encode(PASSWORD.encode()).decode()
    st, j = w.req("PUT", "/api/system/update", raw=body[:1000] + b"x" * (len(body) - 1000), headers={"X-Current-Password": pw64})
    check("an upload that is not a valid bundle is accepted for checking", st == 202, f"{st} {j}")
    for _ in range(60):
        st, j = w.req("GET", "/api/system/update")
        if j.get("state") in ("failed", "rebooting"):
            break
        time.sleep(1)
    check("a corrupt bundle fails the check and nothing is installed", j.get("state") == "failed", f"{st} {j}")
    rc, out = sudo("blikvm-slot status; ls /data/system")
    check("after a failed update A stays first and the staging dir is gone", "boot order:    A B" in out and "update" not in out.split("B attempts")[1], out.replace("\n", "; "))
    st, j = w.req("PUT", "/api/system/update", raw=body, headers={"X-Current-Password": base64.b64encode(b"wrong").decode()})
    check("an update upload with a wrong password is refused", st == 403, f"{st} {j}")
    time.sleep(1.2)
    st, j = w.req("PUT", "/api/system/update", raw=body, headers={"X-Current-Password": pw64})
    check("the update bundle upload is accepted", st == 202, f"{st} {j}")
    counts = boot_slot(q, "B")
    check("U-Boot booted the new slot B", counts == ("B A", "3", "3"), str(counts))
    check_kernel_load(q, "B", "after the update")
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
    rc, out = sudo("blikvm-slot install /data/update")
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
    rc, out = sudo("blikvm-slot status")
    check("after fallback B is first and A has no attempts left",
          "booted slot:   B" in out and "boot order:    B A" in out and "A attempts:    0" in out, out.replace("\n", "; "))


def unhealthy_a(q):
    log("health check: install an image whose sshd cannot start into slot A")

    def break_sshd(root):
        with open(f"{root}/etc/ssh/sshd_config", "a") as f:
            f.write("ThisIsNotAnOption yes\n")

    d = make_bundle("unhealthy", "qemu-test-unhealthy", mutate=break_sshd)
    push_bundle(d)
    sudo("blikvm-slot install /data/update")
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


def factory_reset(q, key):
    global PASSWORD
    log("factory reset")
    w = Web()
    w.login(PASSWORD)
    w.req("PUT", "/api/settings/region", {"region": "FR"})
    sudo("echo before-reset > /data/persist-test")
    st, _ = w.req("POST", "/api/system/factory-reset", {"confirm": "yes", "current_password": PASSWORD})
    check("factory reset needs the typed confirmation", st == 400, str(st))
    st, _ = w.req("POST", "/api/system/factory-reset", {"confirm": "RESET", "current_password": "wrong"})
    check("factory reset needs the current password", st == 403, str(st))
    time.sleep(1.2)
    st, _ = w.req("POST", "/api/system/factory-reset", {"confirm": "RESET", "current_password": PASSWORD})
    check("factory reset is accepted", st == 200, str(st))
    q.expect(r"Factory reset requested: erasing")
    q.expect(r"First boot: creating the data filesystem")
    q.expect(r"blikvm-slot: slot B confirmed")
    PASSWORD = None
    wait_web()
    st, j = Web().req("GET", "/api/setup")
    check("after the reset the web UI is back in first-run setup", st == 200 and j.get("required") is True, f"{st} {j}")
    key2 = host_key()
    check("the reset made a new SSH host key", key2 and key2 != key, "")
    rc, out = ssh("true", check_rc=False)
    check("the reset removed the SSH keys", rc != 0 and "Permission denied" in out, out.strip())
    log("power off by force, put the key on the card again, boot")
    q.proc.kill()
    q.wait_exit()
    put_card_key()
    q = Qemu()
    q.expect(r"Importing SSH keys from the boot partition")
    q.expect(r"blikvm-slot: slot B confirmed")
    wait_ssh()
    rc, out = ssh("sudo -n sh -c 'ls /data /data/system; cat /data/persist-test 2>/dev/null; grep ^admin: /etc/shadow; grep -c ^ssh- /data/ssh/authorized_keys/admin; hostname; logread | grep -c \"setup required\"'", check_rc=False)
    check("after the reset: no settings, no data, admin locked, only the card key, sudo without password, setup code shown",
          "settings.yaml" not in out and "persist" not in out and "admin:*:" in out and "\n1\n" in out
          and "\nblikvm\n" in out and rc == 0, out.strip().replace("\n", "; "))
    st, j = Web().req("POST", "/api/setup", {"code": setup_code(), "user": "admin", "password": WEB_PASSWORD, "confirm": WEB_PASSWORD})
    check("setup works again after the reset", st == 201, f"{st} {j}")
    if st == 201:
        PASSWORD = WEB_PASSWORD
    return q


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
    rc, out = sudo("cat /proc/cmdline; blikvm-slot status")
    check("last-resort boot of B came up and confirmed B",
          "blikvm.lastresort" in out and "B attempts:    3" in out, out.replace("\n", "; "))
    return q


def no_dhcp_boot():
    log("boot with no DHCP server on the network")
    q = Qemu(dhcp=False, pcap=f"{WORK}/net-nodhcp.pcap")
    start = 0
    try:
        q.expect(r"blikvm-slot: slot [AB] confirmed")
        t = timeline(q, start, BOOT_EVENTS)
        report("boot without DHCP (U-Boot at 0)", t["U-Boot"], t)
        wait = t.get("networking done", 1e9) - t.get("networking starts", 0)
        check("with no DHCP server, networking does not hold up the boot", wait < 3, f"{wait:.1f} s")
        out = serial_cmd(q, "rc-status -r; ps -o args | grep -q '^/sbin/udhcpc .*-i eth0' && echo udhcpc-running; "
                            "rc-service sshd status; rc-service blikvmd status; netstat -tln; logread | grep udhcpc | tail -n 4")
        check("with no DHCP server, sshd and blikvmd listen and udhcpc keeps trying in the background",
              "default" in out and "udhcpc-running" in out and out.count("status: started") >= 2
              and ":22 " in out and ":443 " in out, out.strip().replace("\n", "; ")[-400:])
        q.send("sudo -S -p 'sudo-''pw:' poweroff\r")
        q.expect(r"sudo-pw:", timeout=60)
        q.send(PASSWORD + "\r")
        q.wait_exit()
        check("clean power-off without DHCP", q.proc.returncode == 0, str(q.proc.returncode))
    finally:
        if q.proc.poll() is None:
            q.proc.kill()


LINK_DELAY = 7


def late_link_boot():
    log(f"boot with the Ethernet link coming up {LINK_DELAY} s after networking starts")
    pcap = f"{WORK}/net-late.pcap"
    q = Qemu(link=False, pcap=pcap)
    start = 0
    try:
        q.expect(r"\* Starting networking")
        t_net = q.time_at(q.pos)
        time.sleep(max(0.0, t_net + LINK_DELAY - time.time()))
        t_on = time.time()
        q.set_link(True)
        q.expect(r"blikvm-slot: slot [AB] confirmed")
        wait_ssh()
        # No frame passes while the link is down, so the first frame in the
        # capture marks the link coming up, on the capture's own clock.
        t_first = first_packet_time(pcap)
        acks = dhcp_server_times(pcap, 5)
        t = timeline(q, start, BOOT_EVENTS)
        t["link up"] = t_on
        if acks and t_first:
            t["DHCP ACK"] = t_on + acks[0] - t_first
        report("boot with late link (U-Boot at 0)", t["U-Boot"], t)
        check("networking does not wait for the link",
              t.get("networking done", 1e9) - t_net < 3, f"{t.get('networking done', 1e9) - t_net:.1f} s")
        lat = acks[0] - t_first if acks and t_first else None
        check("the lease arrives within 1 s after the link comes up",
              lat is not None and lat < 1, f"{lat:.2f} s" if lat is not None else "no ACK")
        ntp = [x for x in udp_times(pcap, 123) if acks and x > acks[0]]
        end = time.time() + 30
        while not ntp and time.time() < end:
            time.sleep(1)
            ntp = [x for x in udp_times(pcap, 123) if acks and x > acks[0]]
        check("ntpd sends its first query within 5 s after a late lease",
              ntp and ntp[0] - acks[0] < 5, f"{ntp[0] - acks[0]:.2f} s" if ntp else "no NTP query")
        rc, out = ssh("cat /data/dhcp/eth0.ip; ip -4 addr show eth0")
        check("after a late link the address is configured and saved", out.startswith("10.0.2.15") and "inet 10.0.2.15/" in out,
              out.strip().replace("\n", "; "))
        sudo("poweroff", check_rc=False)
        q.wait_exit()
        check("clean power-off after a late link", q.proc.returncode == 0, str(q.proc.returncode))
    finally:
        if q.proc.poll() is None:
            q.proc.kill()


AUTONEG = 2.0


def autoneg_boot():
    log(f"boot with the link coming up {AUTONEG} s after the early eth0 link-up, as the board's PHY does")
    pcap = f"{WORK}/net-autoneg.pcap"
    q = Qemu(link=False, pcap=pcap)
    try:
        q.expect(r"\* Bringing up the eth0 link")
        t_up = q.time_at(q.pos)
        time.sleep(max(0.0, t_up + AUTONEG - time.time()))
        t_on = time.time()
        q.set_link(True)
        q.expect(r"\* Starting networking")
        early = len(pcap_frames(pcap))
        check("eth0 sends frames (IPv6) before networking starts, so the early link-up set it up",
              early > 0, f"{early} frames before networking")
        q.expect(r"blikvm-slot: slot [AB] confirmed")
        wait_ssh()
        t_first = first_packet_time(pcap)
        acks = dhcp_server_times(pcap, 5)
        t = timeline(q, 0, BOOT_EVENTS)
        t["link up"] = t_on
        if acks and t_first:
            t["DHCP ACK"] = t_on + acks[0] - t_first
        report(f"boot with the link up {AUTONEG} s after the early link-up (U-Boot at 0)", t["U-Boot"], t)
        lease = t.get("DHCP ACK", 1e9) - t.get("networking starts", 0)
        check(f"with the early link-up the lease arrives less than {AUTONEG} s after networking starts",
              lease < AUTONEG, f"{lease:.2f} s")
        sudo("poweroff", check_rc=False)
        q.wait_exit()
    finally:
        if q.proc.poll() is None:
            q.proc.kill()


def main():
    prepare()
    log(f"initial ab.env: {read_ab(CARD)!r}")
    q = Qemu()
    try:
        key = first_boot(q)
        reboot_via_helper(q)
        key = second_boot(q, key)
        settings_checks(q)
        settings_file_checks(q)
        update_to_b(q, key)
        broken_a(q)
        unhealthy_a(q)
        q = factory_reset(q, key)
        sudo("poweroff", check_rc=False)
        q.wait_exit()
        log(f"ab.env after power-off: {read_ab(CARD)!r}")
        q = last_resort()
        sudo("poweroff", check_rc=False)
        q.wait_exit()
        check("clean power-off", q.proc.returncode == 0, str(q.proc.returncode))
        no_dhcp_boot()
        late_link_boot()
        autoneg_boot()
    except Exception as e:
        check("test run completed", False, repr(e))
    finally:
        if q.proc.poll() is None:
            q.proc.kill()
    failed = [r for r in results if not r[1]]
    for t in TIMINGS:
        print(t)
    log(f"{len(results) - len(failed)} passed, {len(failed)} failed")
    for name, ok, detail in results:
        print(f"{'PASS' if ok else 'FAIL'}  {name}  {detail}")
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
