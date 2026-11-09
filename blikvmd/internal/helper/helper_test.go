package helper

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
	"golang.org/x/crypto/ssh"
)

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

const testPassword = "correct horse"

type exitCodeError int

func (e exitCodeError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitCodeError) ExitCode() int { return int(e) }

// fakeOS records commands. cryptpw "hashes" with SHA-256 and unix_chkpwd
// compares against the hash in the shadow file, like the real tools.
type fakeOS struct {
	mu       sync.Mutex
	root     string
	cmds     []string
	hostname string
	fail     map[string]error
	// canceled lists the commands that were run with a context that had
	// already ended.
	canceled []string
}

func fakeHash(pw string) string {
	s := sha256.Sum256([]byte(pw))
	return "$6$saltsalt$" + hex.EncodeToString(s[:])
}

func (f *fakeOS) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := strings.Join(append([]string{filepath.Base(name)}, args...), " ")
	f.cmds = append(f.cmds, cmd)
	if ctx.Err() != nil {
		f.canceled = append(f.canceled, cmd)
	}
	if err := f.fail[filepath.Base(name)]; err != nil {
		return nil, err
	}
	switch filepath.Base(name) {
	case "unix_chkpwd":
		b, _ := os.ReadFile(filepath.Join(f.root, ShadowFile))
		pw, ok := strings.CutSuffix(string(stdin), "\x00")
		for _, l := range strings.Split(string(b), "\n") {
			if fl := strings.Split(l, ":"); fl[0] == args[0] && ok && fl[1] == fakeHash(pw) {
				return nil, nil
			}
		}
		return nil, exitCodeError(7)
	case "cryptpw":
		return []byte(fakeHash(string(stdin)) + "\n"), nil
	}
	return nil, nil
}

func (f *fakeOS) Sethostname(n string) error { f.mu.Lock(); f.hostname = n; f.mu.Unlock(); return nil }

func (f *fakeOS) took(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cmds {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func (f *fakeOS) reset() { f.mu.Lock(); f.cmds = nil; f.mu.Unlock() }

type fakeTimer struct {
	fn      func()
	stopped bool
}

func (t *fakeTimer) Stop() bool { t.stopped = true; return true }

type env struct {
	t     *testing.T
	root  string
	os    *fakeOS
	h     *Helper
	clock time.Time
	timer *fakeTimer
}

func write(t *testing.T, p, s string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), mode); err != nil {
		t.Fatal(err)
	}
}

func newEnv(t *testing.T) *env {
	root := t.TempDir()
	e := &env{t: t, root: root, os: &fakeOS{root: root}, clock: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)}
	write(t, filepath.Join(root, AdminUserFile), "admin\n", 0o644)
	write(t, filepath.Join(root, EtcPasswd), "root:x:0:0:root:/root:/bin/sh\nadmin:x:1000:10::/home/admin:/bin/sh\nblikvmd:x:100:101::/dev/null:/sbin/nologin\n", 0o644)
	write(t, filepath.Join(root, ShadowImage), "root:!:20000:0:::::\nadmin:*:20000:0:99999:7:::\nblikvmd:!:20000:0:99999:7:::\n", 0o640)
	write(t, filepath.Join(root, EtcGroup), "shadow:x:42:\n", 0o644)
	if err := os.MkdirAll(filepath.Join(root, "/etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, SystemDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, ShadowFile), filepath.Join(root, EtcShadow)); err != nil {
		t.Fatal(err)
	}
	e.h = New(Paths{Root: root}, e.os, quiet())
	e.h.now = func() time.Time { return e.clock }
	e.h.afterFunc = func(d time.Duration, f func()) stopper { e.timer = &fakeTimer{fn: f}; return e.timer }
	if err := e.h.EnsureShadow(); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) path(abs string) string { return filepath.Join(e.root, abs) }

func (e *env) read(abs string) string {
	b, _ := os.ReadFile(e.path(abs))
	return string(b)
}

func (e *env) call(op string, args any, out any) (Response, func()) {
	e.t.Helper()
	var raw json.RawMessage
	if args != nil {
		b, err := json.Marshal(args)
		if err != nil {
			e.t.Fatal(err)
		}
		raw = b
	}
	resp, after := e.h.Handle(context.Background(), Request{Op: op, Args: raw}, nil)
	if resp.OK && out != nil {
		if err := json.Unmarshal(resp.Result, out); err != nil {
			e.t.Fatal(err)
		}
	}
	return resp, after
}

func (e *env) ok(op string, args any, out any) func() {
	e.t.Helper()
	resp, after := e.call(op, args, out)
	if !resp.OK {
		e.t.Fatalf("%s: %s (%s)", op, resp.Error, resp.Code)
	}
	return after
}

func (e *env) fails(op string, args any, code string) Response {
	e.t.Helper()
	resp, _ := e.call(op, args, nil)
	if resp.OK || (code != "" && resp.Code != code) {
		e.t.Fatalf("%s: want failure %q, got ok=%v code=%q err=%q", op, code, resp.OK, resp.Code, resp.Error)
	}
	return resp
}

func (e *env) setPassword() {
	e.t.Helper()
	e.ok(OpSetInitial, SetInitialArgs{Password: testPassword}, nil)
}

func TestShadowAndAuth(t *testing.T) {
	e := newEnv(t)
	sh := e.read(ShadowFile)
	if !strings.Contains(sh, "admin:*:") || strings.Count(sh, "\n") != 3 {
		t.Fatalf("seeded shadow:\n%s", sh)
	}
	if st, _ := os.Stat(e.path(ShadowFile)); st.Mode().Perm() != 0o640 {
		t.Errorf("shadow mode %v", st.Mode())
	}
	var st AuthState
	e.ok(OpAuthState, nil, &st)
	if st.User != "admin" || st.HasPassword || st.Cred != "" {
		t.Fatalf("%+v", st)
	}
	if err := e.h.writeSudoers(); err != nil {
		t.Fatal(err)
	}
	if got := e.read(RunNoPasswd); got != "admin ALL=(ALL:ALL) NOPASSWD: ALL\n" {
		t.Fatalf("sudoers %q", got)
	}
	e.fails(OpVerify, VerifyArgs{User: "admin", Password: "anything"}, CodeDenied)
	e.clock = e.clock.Add(time.Minute)

	e.fails(OpSetInitial, SetInitialArgs{Password: "short"}, CodeInvalid)
	e.fails(OpSetInitial, SetInitialArgs{Password: "good password\nadmin:x"}, CodeInvalid)
	e.setPassword()
	if !e.os.took("cryptpw -m sha512") || !strings.Contains(e.read(ShadowFile), "admin:"+fakeHash("correct horse")+":") {
		t.Fatalf("password not set with cryptpw:\n%s", e.read(ShadowFile))
	}
	if st, _ := os.Stat(e.path(ShadowFile)); st.Mode().Perm() != 0o640 {
		t.Errorf("shadow mode after a change %v", st.Mode())
	}
	if _, err := os.Stat(e.path(RunNoPasswd)); !errors.Is(err, os.ErrNotExist) {
		t.Error("NOPASSWD rule kept after the password was set")
	}
	e.ok(OpAuthState, nil, &st)
	if !st.HasPassword || len(st.Cred) != 64 {
		t.Fatalf("%+v", st)
	}
	e.fails(OpSetInitial, SetInitialArgs{Password: "another one"}, CodeDenied)

	var v AuthState
	e.ok(OpVerify, VerifyArgs{User: "admin", Password: "correct horse"}, &v)
	if v.Cred != st.Cred {
		t.Error("cred differs")
	}
	if !e.os.took("unix_chkpwd admin nonull") {
		t.Error("unix_chkpwd not used")
	}
	e.fails(OpVerify, VerifyArgs{User: "root", Password: "correct horse"}, CodeDenied)
	for i := 0; i < failBurst-2; i++ {
		e.fails(OpVerify, VerifyArgs{User: "admin", Password: "wrong"}, CodeDenied)
	}
	e.ok(OpVerify, VerifyArgs{User: "admin", Password: "correct horse"}, nil)
	e.fails(OpVerify, VerifyArgs{User: "admin", Password: "wrong"}, CodeDenied)
	r := e.fails(OpVerify, VerifyArgs{User: "admin", Password: "correct horse"}, CodeLimited)
	if r.Retry < 1 {
		t.Error("no retry_after")
	}
	e.clock = e.clock.Add(failRefill)
	e.ok(OpVerify, VerifyArgs{User: "admin", Password: "correct horse"}, nil)
	e.fails(OpVerify, VerifyArgs{User: "admin", Password: "wrong"}, CodeDenied)
	e.fails(OpVerify, VerifyArgs{User: "admin", Password: "correct horse"}, CodeLimited)
	e.clock = e.clock.Add(time.Hour)

	e.fails(OpChangePassword, ChangePasswordArgs{Password: Password{Current: "nope"}, New: "new password 1"}, CodeDenied)
	e.fails(OpChangePassword, ChangePasswordArgs{Password: Password{Current: "correct horse"}, New: strings.Repeat("x", MaxPassword+1)}, CodeInvalid)
	e.ok(OpChangePassword, ChangePasswordArgs{Password: Password{Current: "correct horse"}, New: "new password 1"}, &v)
	if v.Cred == st.Cred {
		t.Error("cred unchanged after a password change")
	}
}

func TestEnsureShadowMerges(t *testing.T) {
	e := newEnv(t)
	write(t, e.path(ShadowFile), "admin:$6$x$y:20000:0:99999:7:::\ngarbage\nadmin:dup:::::::\n", 0o640)
	write(t, e.path(EtcPasswd), e.read(EtcPasswd)+"newsvc:x:200:200::/:/sbin/nologin\n", 0o644)
	write(t, e.path(ShadowImage), e.read(ShadowImage)+"newsvc:!:20001:0:99999:7:::\n", 0o640)
	if err := e.h.EnsureShadow(); err != nil {
		t.Fatal(err)
	}
	got := e.read(ShadowFile)
	want := "admin:$6$x$y:20000:0:99999:7:::\nroot:!:20000:0:::::\nblikvmd:!:20000:0:99999:7:::\nnewsvc:!:20001:0:99999:7:::\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestWiFiAndRegion(t *testing.T) {
	e := newEnv(t)
	e.fails(OpSetWiFi, SetWiFiArgs{WiFi: sysconf.WiFi{Enabled: true, SSID: "home", Security: sysconf.SecWPA2}}, CodeInvalid)
	pw := `pa"ss word\`
	after := e.ok(OpSetWiFi, SetWiFiArgs{WiFi: sysconf.WiFi{Enabled: true, SSID: "home net", Security: sysconf.SecWPA2WP3}, Passphrase: &pw}, nil)
	after()
	if !e.os.took("rc-service blikvm-wifi restart") {
		t.Error("wifi not restarted")
	}
	conf := e.read(RunWPA)
	if !strings.Contains(conf, "ssid=686f6d65206e6574\n") || !strings.Contains(conf, `sae_password="pa"ss word\"`) {
		t.Fatalf("conf:\n%s", conf)
	}
	if st, _ := os.Stat(e.path(RunWPA)); st.Mode().Perm() != 0o600 {
		t.Error("wpa conf mode")
	}
	if st, _ := os.Stat(e.path(SecretsFile)); st.Mode().Perm() != 0o600 {
		t.Error("secrets mode")
	}
	if strings.Contains(e.read(SettingsFile), "pa\\\"ss") {
		t.Error("passphrase in settings.json")
	}
	var g GetResult
	e.ok(OpGet, nil, &g)
	if !g.WiFiHasSecret || g.Settings.WiFi.SSID != "home net" || g.WiFiTemplate != "built-in" {
		t.Fatalf("%+v", g)
	}
	e.ok(OpSetWiFi, SetWiFiArgs{WiFi: sysconf.WiFi{Enabled: true, SSID: "home net", Security: sysconf.SecWPA2}}, nil)
	if !strings.Contains(e.read(RunWPA), "psk=") {
		t.Error("kept passphrase not used")
	}
	bad := "short"
	e.fails(OpSetWiFi, SetWiFiArgs{WiFi: sysconf.WiFi{Enabled: true, SSID: "x", Security: sysconf.SecWPA2}, Passphrase: &bad}, CodeInvalid)

	e.fails(OpSetRegion, SetRegionArgs{Region: "XX"}, CodeInvalid)
	e.fails(OpSetRegion, SetRegionArgs{Region: "de; reboot"}, CodeInvalid)
	e.os.reset()
	e.ok(OpSetRegion, SetRegionArgs{Region: "DE"}, nil)
	if !e.os.took("iw reg set DE") || !strings.Contains(e.read(RunWPA), "country=DE\n") {
		t.Errorf("region not applied: %v\n%s", e.os.cmds, e.read(RunWPA))
	}
	e.os.reset()
	e.ok(OpSetRegion, SetRegionArgs{Region: ""}, nil)
	if !e.os.took("iw reg set 00") || strings.Contains(e.read(RunWPA), "country=") {
		t.Errorf("no region did not fall back to the world domain: %v\n%s", e.os.cmds, e.read(RunWPA))
	}

	write(t, e.path(WPAOverride), "network={\n\tssid={{.SSIDHex}}\n\tkey_mgmt=NONE\n}\n", 0o666)
	e.ok(OpSetWiFi, SetWiFiArgs{WiFi: sysconf.WiFi{Enabled: true, SSID: "home net", Security: sysconf.SecWPA2}}, nil)
	if !strings.Contains(e.read(RunWPA), "psk=") {
		t.Error("a world-writable override template was used")
	}
	if err := os.Chmod(e.path(WPAOverride), 0o644); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() == 0 {
		e.ok(OpSetWiFi, SetWiFiArgs{WiFi: sysconf.WiFi{Enabled: true, SSID: "home net", Security: sysconf.SecWPA2}}, nil)
		if strings.Contains(e.read(RunWPA), "psk=") {
			t.Error("root-owned override not used")
		}
	}

	e.ok(OpSetWiFi, SetWiFiArgs{WiFi: sysconf.WiFi{Enabled: false, SSID: "home net"}}, nil)
	if _, err := os.Stat(e.path(RunWPA)); !errors.Is(err, os.ErrNotExist) {
		t.Error("wpa conf kept with Wi-Fi off")
	}
	if _, err := os.Stat(e.path(RunWiFiOff)); err != nil {
		t.Error("no wifi-off marker, so a hand-written config would still start Wi-Fi")
	}
}

func TestNetworkConfirmRevert(t *testing.T) {
	e := newEnv(t)
	static := sysconf.Network{Hostname: "kvm1", Mode: sysconf.ModeStatic, Address: "10.0.2.15", Prefix: 24, Gateway: "10.0.2.2", DNS: []string{"10.0.2.3"}, NTP: []string{"10.0.2.2"}}
	e.fails(OpSetNetwork, SetNetworkArgs{Network: sysconf.Network{Mode: sysconf.ModeStatic, Address: "10.0.2.15"}}, CodeInvalid)
	e.fails(OpSetNetwork, SetNetworkArgs{Network: static, Timeout: 5}, CodeInvalid)
	var p Pending
	apply := e.ok(OpSetNetwork, SetNetworkArgs{Network: static}, &p)
	if e.os.took("ifdown") {
		t.Fatal("network applied before the answer")
	}
	apply()
	if !p.Deadline.Equal(e.clock.Add(60*time.Second)) || p.Previous.Mode != sysconf.ModeDHCP {
		t.Fatalf("%+v", p)
	}
	for _, c := range []string{"ifdown -i", "ip -4 addr flush dev eth0", "ifup -i", "rc-service --ifstarted ntpd restart"} {
		if !e.os.took(c) {
			t.Errorf("missing %q in %v", c, e.os.cmds)
		}
	}
	if e.os.hostname != "kvm1" {
		t.Error("hostname not set")
	}
	if !strings.Contains(e.read(RunInterfaces), "address 10.0.2.15/24") || e.read(RunUdhcpc) != "RESOLV_CONF=no\n" ||
		!strings.Contains(e.read(RunResolv), "nameserver 10.0.2.3") || !strings.Contains(e.read(RunNTPD), "-p 10.0.2.2") {
		t.Error("runtime files not written")
	}
	e.fails(OpSetNetwork, SetNetworkArgs{Network: static}, CodeBusy)

	e.os.reset()
	e.timer.fn()
	if _, err := os.Stat(e.path(PendingFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("pending file kept after revert")
	}
	s, _ := sysconf.Load(e.path(SettingsFile))
	if s.Network.Mode != sysconf.ModeDHCP || e.os.hostname != "blikvm" || !e.os.took("ifup") {
		t.Fatalf("not reverted: %+v %v", s.Network, e.os.cmds)
	}
	if !strings.Contains(e.read(RunInterfaces), "use blikvm-dhcp") {
		t.Error("interfaces not reverted")
	}
	if _, err := os.Stat(e.path(RunUdhcpc)); !errors.Is(err, os.ErrNotExist) {
		t.Error("udhcpc fragment kept")
	}
	e.fails(OpConfirmNetwork, nil, CodeNotFound)

	e.ok(OpSetNetwork, SetNetworkArgs{Network: static, Timeout: 120}, nil)()
	e.ok(OpConfirmNetwork, nil, nil)
	if !e.timer.stopped {
		t.Error("timer not stopped")
	}
	if s, _ := sysconf.Load(e.path(SettingsFile)); s.Network.Address != "10.0.2.15" {
		t.Error("confirmed settings not kept")
	}

	e.os.reset()
	e.ok(OpSetNetwork, SetNetworkArgs{Network: sysconf.Network{Hostname: "kvm1", Mode: sysconf.ModeStatic, Address: "10.0.2.15", Prefix: 24, Gateway: "10.0.2.2", DNS: []string{"1.1.1.1"}, NTP: []string{"10.0.2.2"}}}, nil)()
	if e.os.took("ifdown") || e.os.took("ntpd") {
		t.Errorf("a DNS-only change bounced eth0 or ntpd: %v", e.os.cmds)
	}
	e.ok(OpRevertNetwork, nil, nil)()
	if !strings.Contains(e.read(RunResolv), "10.0.2.3") {
		t.Error("revert did not restore DNS")
	}

	e.ok(OpSetNetwork, SetNetworkArgs{Network: sysconf.Network{Mode: sysconf.ModeDHCP}}, nil)
	h2 := New(Paths{Root: e.root}, e.os, quiet())
	if err := h2.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s, _ := sysconf.Load(e.path(SettingsFile)); s.Network.Mode != sysconf.ModeStatic {
		t.Error("boot did not revert an unconfirmed change")
	}
	if _, err := os.Stat(e.path(PendingFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("pending file kept after boot")
	}
}

func TestResumePending(t *testing.T) {
	e := newEnv(t)
	e.ok(OpSetNetwork, SetNetworkArgs{Network: sysconf.Network{Hostname: "x", Mode: sysconf.ModeDHCP}}, nil)
	h2 := New(Paths{Root: e.root}, e.os, quiet())
	var fired func()
	h2.afterFunc = func(d time.Duration, f func()) stopper { fired = f; return &fakeTimer{} }
	h2.Start(context.Background())
	if h2.pending == nil || fired == nil {
		t.Fatal("pending change not resumed")
	}
	fired()
	if s, _ := sysconf.Load(e.path(SettingsFile)); s.Network.Hostname != "" {
		t.Error("resumed timer did not revert")
	}
}

func edKey(comment string) string {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	sp, _ := ssh.NewPublicKey(pub)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " " + comment
}

func TestSSHAndKeys(t *testing.T) {
	e := newEnv(t)
	e.setPassword()
	e.fails(OpSetSSH, SetSSHArgs{SSH: sysconf.SSH{Disabled: true}, Password: Password{Current: "bad"}}, CodeDenied)
	e.clock = e.clock.Add(time.Minute)
	after := e.ok(OpSetSSH, SetSSHArgs{SSH: sysconf.SSH{Disabled: true}, Password: Password{Current: "correct horse"}}, nil)
	after()
	if !strings.Contains(e.read(RunSSHD), "ListenAddress=127.0.0.1") || !e.os.took("rc-service sshd restart") {
		t.Error("ssh off not applied")
	}
	e.fails(OpSetSSH, SetSSHArgs{SSH: sysconf.SSH{Disabled: true, PasswordLogin: true}, Password: Password{Current: "correct horse"}}, CodeInvalid)
	e.ok(OpSetSSH, SetSSHArgs{SSH: sysconf.SSH{PasswordLogin: true}, Password: Password{Current: "correct horse"}}, nil)
	if !strings.Contains(e.read(RunSSHD), "PasswordAuthentication=yes") {
		t.Error("password login not applied")
	}
	e.ok(OpSetSSH, SetSSHArgs{Password: Password{Current: "correct horse"}}, nil)
	if _, err := os.Stat(e.path(RunSSHD)); !errors.Is(err, os.ErrNotExist) {
		t.Error("sshd fragment kept for the default")
	}

	k1, k2 := edKey("one"), edKey("two")
	e.fails(OpAddKey, AddKeyArgs{Key: "nonsense", Password: Password{Current: "correct horse"}}, CodeInvalid)
	e.ok(OpAddKey, AddKeyArgs{Key: k1, Password: Password{Current: "correct horse"}}, nil)
	e.fails(OpAddKey, AddKeyArgs{Key: k1, Password: Password{Current: "correct horse"}}, CodeInvalid)
	e.fails(OpAddKey, AddKeyArgs{Key: k2, Password: Password{Current: "wrong"}}, CodeDenied)
	e.clock = e.clock.Add(time.Minute)
	file := e.path(filepath.Join(KeysDir, "admin"))
	if !strings.Contains(e.read(filepath.Join(KeysDir, "admin")), k1) {
		t.Fatal("key not written")
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o644 {
		t.Error("keys file mode")
	}
	card := filepath.Join(e.root, "card_authorized_keys")
	write(t, card, k1+"\n"+k2+"\ncommand=\"x\" "+k2+"\nnot a key\n", 0o644)
	added, bad, err := e.h.ImportKeys(card)
	if err != nil || added != 1 || bad != 2 {
		t.Fatalf("import: %d %d %v", added, bad, err)
	}
	var g GetResult
	e.ok(OpGet, nil, &g)
	if len(g.Keys) != 2 || g.Keys[1].Comment != "two" {
		t.Fatalf("%+v", g.Keys)
	}
	e.fails(OpRemoveKey, RemoveKeyArgs{Fingerprint: "SHA256:none", Password: Password{Current: "correct horse"}}, CodeNotFound)
	e.ok(OpRemoveKey, RemoveKeyArgs{Fingerprint: g.Keys[0].Fingerprint, Password: Password{Current: "correct horse"}}, nil)
	if strings.Contains(e.read(filepath.Join(KeysDir, "admin")), k1) {
		t.Error("key not removed")
	}
	if err := os.Symlink(file, card+".link"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.h.ImportKeys(card + ".link"); err == nil {
		t.Error("a symlink was imported")
	}
}

func TestDeviceAndPower(t *testing.T) {
	e := newEnv(t)
	tr := true
	var r SetDeviceResult
	after := e.ok(OpSetDevice, SetDeviceArgs{Device: sysconf.Device{RelativeMouse: &tr}}, &r)
	if !r.Restart || !r.Gadget {
		t.Fatalf("%+v", r)
	}
	after()
	if !e.os.took("rc-service blikvmd stop") || !e.os.took("rc-service blikvmd-prepare restart") || !e.os.took("rc-service blikvmd start") {
		t.Errorf("%v", e.os.cmds)
	}
	sec := 30
	e.ok(OpSetDevice, SetDeviceArgs{Device: sysconf.Device{RelativeMouse: &tr, ScreenTimeout: &sec}}, &r)
	if r.Gadget {
		t.Error("screen change rebuilt the gadget")
	}
	bad := 1
	e.fails(OpSetDevice, SetDeviceArgs{Device: sysconf.Device{ScreenBrightness: &bad}}, CodeInvalid)
	e.fails(OpReboot, ConfirmArgs{}, CodeInvalid)
	e.os.reset()
	e.ok(OpPoweroff, ConfirmArgs{Confirm: true}, nil)()
	if !e.os.took("poweroff") {
		t.Error("poweroff not run")
	}
	e.fails("rm-rf", nil, CodeInvalid)
	e.fails(OpReboot, json.RawMessage(`{"confirm":true,"extra":1}`), CodeInvalid)
}

func TestAfterOutlivesRequest(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	resp, after := e.h.Handle(ctx, Request{Op: OpReboot, Args: json.RawMessage(`{"confirm":true}`)}, nil)
	if !resp.OK || after == nil {
		t.Fatal(resp.Error)
	}
	cancel()
	after()
	if !e.os.took("reboot") || len(e.os.canceled) != 0 {
		t.Errorf("ran %v, with an ended context %v", e.os.cmds, e.os.canceled)
	}
}

func TestFactoryReset(t *testing.T) {
	e := newEnv(t)
	e.setPassword()
	e.fails(OpFactoryReset, FactoryResetArgs{Password: Password{Current: "correct horse"}, Confirm: "yes"}, CodeInvalid)
	if _, err := os.Stat(e.path(FactoryMarker)); err == nil {
		t.Fatal("marker written without the confirm word")
	}
	e.fails(OpFactoryReset, FactoryResetArgs{Password: Password{Current: "x"}, Confirm: FactoryResetWord}, CodeDenied)
	e.clock = e.clock.Add(time.Minute)
	e.os.reset()
	e.ok(OpFactoryReset, FactoryResetArgs{Password: Password{Current: "correct horse"}, Confirm: FactoryResetWord}, nil)()
	if _, err := os.Stat(e.path(FactoryMarker)); err != nil || !e.os.took("reboot") {
		t.Fatal("factory reset not started", err)
	}
}

type entry struct {
	name string
	data []byte
	typ  byte
}

func mkTar(t *testing.T, es []entry) []byte {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range es {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		hd := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.data)), Typeflag: typ}
		if typ != tar.TypeReg {
			hd.Size = 0
			hd.Linkname = "/etc/shadow"
		}
		if err := tw.WriteHeader(hd); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write(e.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	tw.Close()
	return b.Bytes()
}

func bundle() []entry {
	sq := append([]byte("hsqs"), make([]byte, 4000)...)
	img := make([]byte, 4096)
	copy(img[56:], "ARM\x64")
	dtb := make([]byte, 64)
	binary.BigEndian.PutUint32(dtb, 0xd00dfeed)
	sum := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	sums := fmt.Sprintf("%s  root.sqfs\n%s  Image\n%s  *board.dtb\n", sum(sq), sum(img), sum(dtb))
	return []entry{{name: "./", typ: tar.TypeDir}, {name: "./root.sqfs", data: sq}, {name: "Image", data: img}, {name: "board.dtb", data: dtb}, {name: "SHA256SUMS", data: []byte(sums)}}
}

func TestExtractBundle(t *testing.T) {
	free := func() int64 { return 1 << 30 }
	dir := filepath.Join(t.TempDir(), "update")
	if err := ExtractBundle(bytes.NewReader(mkTar(t, bundle())), dir, free); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Error("dir mode")
	}
	cases := map[string]func([]entry) []entry{
		"extra file":   func(e []entry) []entry { return append(e, entry{name: "evil.sh", data: []byte("x")}) },
		"path escape":  func(e []entry) []entry { e[1].name = "../root.sqfs"; return e },
		"symlink":      func(e []entry) []entry { e[3] = entry{name: "board.dtb", typ: tar.TypeSymlink}; return e },
		"duplicate":    func(e []entry) []entry { return append(e, e[2]) },
		"missing":      func(e []entry) []entry { return e[:4] },
		"bad checksum": func(e []entry) []entry { e[2].data = append([]byte(nil), e[2].data...); e[2].data[100] = 1; return e },
		"bad magic": func(e []entry) []entry {
			e[1].data = make([]byte, 10)
			s := sha256.Sum256(e[1].data)
			e[4].data = []byte(strings.Replace(string(e[4].data), strings.Fields(string(e[4].data))[0], hex.EncodeToString(s[:]), 1))
			return e
		},
		"sums extra line": func(e []entry) []entry { e[4].data = append(e[4].data, []byte("x  ../../etc/passwd\n")...); return e },
		"not tar":         nil,
	}
	for name, mut := range cases {
		var data []byte
		if mut == nil {
			data = []byte("this is not a tar file at all, just text that goes on for a while........................................................................................................................................................................................................................................................................................................................................................................................................................................................................................................")
		} else {
			data = mkTar(t, mut(bundle()))
		}
		if err := ExtractBundle(bytes.NewReader(data), dir, free); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := ExtractBundle(bytes.NewReader(mkTar(t, bundle())), dir, func() int64 { return 1000 }); err == nil {
		t.Error("no free space check")
	}
}

func TestUpdateInstall(t *testing.T) {
	e := newEnv(t)
	e.setPassword()
	f, err := os.Create(filepath.Join(e.root, "upload.tar"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(mkTar(t, bundle())); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	e.h.freeBytesFn = func() int64 { return 1 << 30 }
	resp, _ := e.h.Handle(context.Background(), Request{Op: OpUpdateInstall, Args: json.RawMessage(`{"current_password":"correct horse"}`)}, f)
	if !resp.OK {
		t.Fatal(resp.Error)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if st := e.h.updateStatus(); st.State == UpdFailed || e.os.took("reboot") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := e.h.updateStatus(); st.State != UpdRebooting || !e.os.took("blikvm-slot install "+e.path(UpdateDir)) {
		t.Fatalf("%+v %v", st, e.os.cmds)
	}
	if _, err := os.Stat(e.path(UpdateDir)); !errors.Is(err, os.ErrNotExist) {
		t.Error("staging dir kept")
	}
	resp, _ = e.h.Handle(context.Background(), Request{Op: OpUpdateInstall, Args: json.RawMessage(`{"current_password":"correct horse"}`)}, nil)
	if resp.OK {
		t.Error("install without a file accepted")
	}
}

// serve runs srv until ctx ends and fails the test if Serve fails. The test
// must end ctx before its cleanups run.
func serve(t *testing.T, ctx context.Context, srv *Server, ln *net.UnixListener) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

func TestServerSocket(t *testing.T) {
	e := newEnv(t)
	sock := filepath.Join(e.root, "run", "helper.sock")
	ln, err := Listen(sock, os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(sock); st.Mode().Perm() != 0o660 {
		t.Errorf("socket mode %v", st.Mode())
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := &Server{H: e.h, AllowUID: []int{os.Getuid()}}
	serve(t, ctx, srv, ln)
	c := &Client{Path: sock}
	var st AuthState
	if err := c.Call(ctx, OpAuthState, nil, nil, &st); err != nil || st.User != "admin" {
		t.Fatal(st, err)
	}
	err = c.Call(ctx, OpSetRegion, SetRegionArgs{Region: "ZZ"}, nil, nil)
	var he *Error
	if !errors.As(err, &he) || he.Code != CodeInvalid {
		t.Fatalf("%v", err)
	}
	f, _ := os.Open(e.path(EtcPasswd))
	defer f.Close()
	if err := c.Call(ctx, OpGet, nil, f, nil); err == nil {
		t.Error("a file was accepted for an op that takes none")
	}

	var d net.Dialer
	raw, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Write([]byte(strings.Repeat("x", MaxRequest+10))); err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(raw)
	if !strings.Contains(string(b), "too long") {
		t.Errorf("long request: %s", b)
	}
	raw.Close()

	if os.Getuid() != 0 {
		sock2 := filepath.Join(e.root, "run", "closed.sock")
		ln2, err := Listen(sock2, os.Getgid())
		if err != nil {
			t.Fatal(err)
		}
		serve(t, ctx, &Server{H: e.h}, ln2)
		if err := (&Client{Path: sock2}).Call(ctx, OpAuthState, nil, nil, &st); err == nil {
			t.Error("a peer that is not allowed got an answer")
		}
	}
	if err := (&Client{Path: filepath.Join(e.root, "none.sock")}).Call(ctx, OpGet, nil, nil, nil); !errors.Is(err, ErrUnavailable) {
		t.Errorf("missing socket: %v", err)
	}

	var l Caller = Local{H: e.h}
	if err := l.Call(ctx, OpAuthState, nil, nil, &st); err != nil {
		t.Fatal(err)
	}
}

func TestRunDirStaysOpen(t *testing.T) {
	e := newEnv(t)
	if err := e.h.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(e.path(RunDir))
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("%s mode %v %v: blikvmd must reach the socket and FIFO in it", RunDir, st.Mode(), err)
	}
	if st, _ := os.Stat(e.path(RunSudoersDir)); st.Mode().Perm() != 0o750 {
		t.Fatalf("sudoers dir mode %v", st.Mode())
	}
}

func TestBackoffParallel(t *testing.T) {
	e := newEnv(t)
	e.setPassword()
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[string]int{}
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _ := e.h.Handle(context.Background(), Request{Op: OpVerify, Args: json.RawMessage(`{"user":"admin","password":"wrong"}`)}, nil)
			mu.Lock()
			codes[r.Code]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes[CodeDenied] != failBurst || codes[CodeLimited] != 50-failBurst {
		t.Fatalf("parallel wrong passwords: %v", codes)
	}
}

func TestStaleRevertApplyIsSkipped(t *testing.T) {
	e := newEnv(t)
	static := sysconf.Network{Mode: sysconf.ModeStatic, Address: "10.0.2.15", Prefix: 24}
	e.ok(OpSetNetwork, SetNetworkArgs{Network: static}, nil)()
	revertApply := e.ok(OpRevertNetwork, nil, nil)
	e.ok(OpSetNetwork, SetNetworkArgs{Network: static}, nil)()
	e.os.reset()
	revertApply()
	if e.os.took("ifup") {
		t.Fatal("a stale revert was applied over a newer change")
	}
	if !strings.Contains(e.read(RunInterfaces), "10.0.2.15/24") {
		t.Fatal("runtime files do not match the pending change")
	}
}

func TestAdvanced(t *testing.T) {
	e := newEnv(t)
	port, cx := 8443, 4
	var r SetDeviceResult
	after := e.ok(OpSetAdvanced, SetAdvancedArgs{Advanced: sysconf.Advanced{HTTPSPort: &port, AudioComplexity: &cx}}, &r)
	if !r.Restart || r.Gadget {
		t.Fatalf("%+v", r)
	}
	after()
	if !e.os.took("rc-service blikvmd restart") {
		t.Errorf("%v", e.os.cmds)
	}
	s, err := sysconf.Load(e.path(SettingsFile))
	if err != nil || *s.Advanced.HTTPSPort != 8443 || *s.Advanced.AudioComplexity != 4 {
		t.Fatal(s, err)
	}
	bad := 0
	e.fails(OpSetAdvanced, SetAdvancedArgs{Advanced: sysconf.Advanced{HTTPSPort: &bad}}, CodeInvalid)
	e.fails(OpSetAdvanced, json.RawMessage(`{"advanced":{"https_port":443,"bogus":1}}`), CodeInvalid)
}

func TestBootConvertsJSON(t *testing.T) {
	e := newEnv(t)
	write(t, e.path(LegacySettingsFile), `{"version":1,"network":{"mode":"dhcp","hostname":"oldbox"},"region":"DE","device":{"atx":"disabled"}}`, 0o640)
	write(t, e.path(LegacySecretsFile), `{"wifi_passphrase":"correct horse"}`, 0o600)
	if err := e.h.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{LegacySettingsFile, LegacySecretsFile} {
		if _, err := os.Stat(e.path(f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s kept", f)
		}
	}
	s, err := sysconf.Load(e.path(SettingsFile))
	if err != nil || s.Network.Hostname != "oldbox" || s.Region != "DE" || *s.Device.ATX != "disabled" {
		t.Fatal(s, err)
	}
	if st, _ := os.Stat(e.path(SettingsFile)); st.Mode().Perm() != 0o640 {
		t.Errorf("settings mode %v", st.Mode())
	}
	sec, err := sysconf.LoadSecrets(e.path(SecretsFile))
	if err != nil || sec.WiFiPassphrase != "correct horse" {
		t.Fatal(sec, err)
	}
	if st, _ := os.Stat(e.path(SecretsFile)); st.Mode().Perm() != 0o600 {
		t.Errorf("secrets mode %v", st.Mode())
	}
	if e.os.hostname != "oldbox" {
		t.Errorf("converted host name not applied: %v", e.os.cmds)
	}

	write(t, e.path(LegacySettingsFile), `{"version":1,"network":{"mode":"dhcp","hostname":"stale"}}`, 0o640)
	if err := e.h.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.path(LegacySettingsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a stale JSON file next to the YAML file was kept")
	}
	if s, _ := sysconf.Load(e.path(SettingsFile)); s.Network.Hostname != "oldbox" {
		t.Error("a stale JSON file replaced the YAML settings")
	}

	os.Remove(e.path(SettingsFile))
	write(t, e.path(LegacySettingsFile), `{"version":1,"network":{"mode":"dhcp"},"bogus":true}`, 0o640)
	if err := e.h.Boot(context.Background()); err == nil {
		t.Error("a broken JSON file converted without an error")
	}
	if _, err := os.Stat(e.path(LegacySettingsFile)); err != nil {
		t.Error("a broken JSON file was removed")
	}
	if _, err := os.Stat(e.path(SettingsFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a broken JSON file was converted")
	}
}

func TestBootConvertsPendingJSON(t *testing.T) {
	e := newEnv(t)
	e.ok(OpSetNetwork, SetNetworkArgs{Network: sysconf.Network{Mode: sysconf.ModeStatic, Address: "10.0.2.15", Prefix: 24}}, nil)()
	os.Remove(e.path(PendingFile))
	write(t, e.path(LegacyPendingFile), `{"previous":{"hostname":"","mode":"dhcp"},"next":{"hostname":"","mode":"static","address":"10.0.2.15","prefix":24},"deadline":"2026-11-08T12:01:00Z","applied":"2026-11-08T12:00:00Z"}`, 0o600)
	h2 := New(Paths{Root: e.root}, e.os, quiet())
	if err := h2.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s, _ := sysconf.Load(e.path(SettingsFile)); s.Network.Mode != sysconf.ModeDHCP {
		t.Error("boot did not revert the unconfirmed change from the JSON file")
	}
	for _, f := range []string{LegacyPendingFile, PendingFile} {
		if _, err := os.Stat(e.path(f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s kept after boot", f)
		}
	}
}

func TestPendingRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.ok(OpSetNetwork, SetNetworkArgs{Network: sysconf.Network{Mode: sysconf.ModeStatic, Address: "10.0.2.15", Prefix: 24}}, nil)
	p, err := e.h.loadPending()
	if err != nil || p == nil || !p.Deadline.Equal(e.clock.Add(DefaultConfirm*time.Second)) || p.Next.Address != "10.0.2.15" {
		t.Fatalf("%+v %v\n%s", p, err, e.read(PendingFile))
	}
	write(t, e.path(PendingFile), e.read(PendingFile)+"extra: 1\n", 0o600)
	if _, err := e.h.loadPending(); err == nil {
		t.Error("unknown key in the pending file accepted")
	}
}
