package sysconf

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func TestHostname(t *testing.T) {
	for _, h := range []string{"blikvm", "kvm-1", "1kvm", "a.b.c", strings.Repeat("a", 63)} {
		if !ValidHostname(h) {
			t.Errorf("%q should be valid", h)
		}
	}
	for _, h := range []string{"", "-a", "a-", "a..b", "a_b", "a b", "kvm;reboot", strings.Repeat("a", 64), "ä", "a.", "$(id)"} {
		if ValidHostname(h) {
			t.Errorf("%q should be invalid", h)
		}
	}
}

func TestNetworkValidate(t *testing.T) {
	good := []Network{
		{Mode: ModeDHCP},
		{Mode: ModeDHCP, Hostname: "kvm", DNS: []string{"1.1.1.1", "2606:4700::1111"}, NTP: []string{"time.example.org", "192.0.2.1"}},
		{Mode: ModeStatic, Address: "192.168.1.10", Prefix: 24, Gateway: "192.168.1.1"},
		{Mode: ModeStatic, Address: "10.0.0.5", Prefix: 32},
		{Mode: ModeStatic, Address: "10.0.0.5", Prefix: 31, Gateway: "10.0.0.4"},
	}
	for _, n := range good {
		if err := n.Validate(); err != nil {
			t.Errorf("%+v: %v", n, err)
		}
	}
	bad := []Network{
		{Mode: "bridge"},
		{Mode: ModeDHCP, Address: "10.0.0.1"},
		{Mode: ModeStatic, Address: "300.1.1.1", Prefix: 24},
		{Mode: ModeStatic, Address: "fe80::1", Prefix: 64},
		{Mode: ModeStatic, Address: "127.0.0.1", Prefix: 8},
		{Mode: ModeStatic, Address: "192.168.1.0", Prefix: 24},
		{Mode: ModeStatic, Address: "192.168.1.255", Prefix: 24},
		{Mode: ModeStatic, Address: "192.168.1.10", Prefix: 0},
		{Mode: ModeStatic, Address: "192.168.1.10", Prefix: 33},
		{Mode: ModeStatic, Address: "192.168.1.10", Prefix: 24, Gateway: "192.168.2.1"},
		{Mode: ModeStatic, Address: "192.168.1.10", Prefix: 24, Gateway: "192.168.1.10"},
		{Mode: ModeStatic, Address: "192.168.1.10 ", Prefix: 24},
		{Mode: ModeDHCP, DNS: []string{"1.1.1.1", "1.0.0.1", "8.8.8.8", "8.8.4.4"}},
		{Mode: ModeDHCP, DNS: []string{"dns.google"}},
		{Mode: ModeDHCP, DNS: []string{"fe80::1%eth0"}},
		{Mode: ModeDHCP, NTP: []string{"pool.ntp.org -l"}},
		{Mode: ModeDHCP, NTP: []string{"'x'"}},
		{Mode: ModeDHCP, Hostname: "bad host"},
	}
	for _, n := range bad {
		if err := n.Validate(); err == nil {
			t.Errorf("%+v should be refused", n)
		}
	}
}

func TestRegions(t *testing.T) {
	if !ValidRegion("US") || !ValidRegion("DE") || !ValidRegion("00") {
		t.Fatal("known codes refused")
	}
	for _, c := range []string{"us", "XX", "USA", "", "U"} {
		if ValidRegion(c) {
			t.Errorf("%q accepted", c)
		}
	}
	if n := len(Regions()); n != 250 {
		t.Errorf("%d regions", n)
	}
}

func TestDeviceValidate(t *testing.T) {
	if err := (&Device{ScreenTimeout: ptr(60), ScreenBrightness: ptr(50), VendorID: ptr[uint16](0x1d6b), ATX: ptr("disabled")}).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []Device{{ScreenTimeout: ptr(-1)}, {ScreenBrightness: ptr(0)}, {ScreenBrightness: ptr(101)}, {VendorID: ptr[uint16](0)}, {ATX: ptr("on")}} {
		if d.Validate() == nil {
			t.Errorf("%+v accepted", d)
		}
	}
	a, b := Device{}, Device{RelativeMouse: ptr(true)}
	if !a.NeedsGadget(b) || a.NeedsGadget(Device{ScreenOn: ptr(false)}) || !b.NeedsGadget(Device{RelativeMouse: ptr(false)}) {
		t.Error("NeedsGadget")
	}
}

func TestDecodeStrict(t *testing.T) {
	if _, err := Decode([]byte("version: 1\nnetwork:\n  mode: dhcp\nbogus: 1\n")); err == nil {
		t.Error("unknown key accepted")
	}
	if _, err := Decode([]byte("version: 1\nnetwork:\n  mode: dhcp\ndevice:\n  screen_brightnes: 50\n")); err == nil {
		t.Error("unknown nested key accepted")
	}
	if _, err := Decode([]byte("version: 2\nnetwork:\n  mode: dhcp\n")); err == nil {
		t.Error("wrong version accepted")
	}
	if _, err := Decode([]byte("version: 1\nnetwork:\n  mode: static\n  address: 1.2.3.4\n")); err == nil {
		t.Error("invalid network accepted")
	}
	if _, err := Decode([]byte(`{"version":1,"network":{"mode":"dhcp"},"bogus":1}`)); err == nil {
		t.Error("unknown key in flow style accepted")
	}
	s, err := Decode(Marshal(Default()))
	if err != nil || s.Network.Mode != ModeDHCP {
		t.Fatal(s, err)
	}
	dir := t.TempDir()
	if s, err := Load(filepath.Join(dir, "none.yaml")); err != nil || s.Version != Version {
		t.Fatal(s, err)
	}
	p := filepath.Join(dir, "s.yaml")
	want := Default()
	want.Region = "DE"
	want.SSH.PasswordLogin = true
	if err := WriteFile(p, Marshal(want), 0o640, -1, -1); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", st.Mode())
	}
	got, err := Load(p)
	if err != nil || got.Region != "DE" || !got.SSH.PasswordLogin {
		t.Fatal(got, err)
	}
	bad := Default()
	bad.SSH = SSH{Disabled: true, PasswordLogin: true}
	if bad.Validate() == nil {
		t.Error("password login with SSH off accepted")
	}
}

func TestDecodeLegacy(t *testing.T) {
	s, err := DecodeLegacy([]byte(`{"version":1,"network":{"mode":"dhcp","dns":["1.1.1.1"]},"region":"DE","device":{"vendor_id":4660,"atx":"disabled"}}`))
	if err != nil || s.Region != "DE" || *s.Device.VendorID != 0x1234 || *s.Device.ATX != "disabled" || s.Network.DNS[0] != "1.1.1.1" {
		t.Fatal(s, err)
	}
	back, err := Decode(Marshal(s))
	if err != nil || !reflect.DeepEqual(back, s) {
		t.Fatalf("YAML round trip: %+v %v", back, err)
	}
	if _, err := DecodeLegacy([]byte(`{"version":1,"network":{"mode":"dhcp"},"bogus":1}`)); err == nil {
		t.Error("unknown JSON field accepted")
	}
	if _, err := DecodeLegacy([]byte(`{"version":1,"network":{"mode":"dhcp"}} {}`)); err == nil {
		t.Error("trailing JSON accepted")
	}
	sec, err := DecodeLegacySecrets([]byte(`{"wifi_passphrase":"no: really # 1"}`))
	if err != nil || sec.WiFiPassphrase != "no: really # 1" {
		t.Fatal(sec, err)
	}
	if got, err := DecodeSecrets(Marshal(sec)); err != nil || got != sec {
		t.Fatalf("secrets round trip: %+v %v", got, err)
	}
	if _, err := DecodeSecrets([]byte("wifi_passphrase: short\n")); err == nil {
		t.Error("short passphrase accepted")
	}
	if _, err := DecodeSecrets([]byte("wifi_pass: abcdefgh\n")); err == nil {
		t.Error("unknown secrets key accepted")
	}
}

func TestAdvancedValidate(t *testing.T) {
	good := Advanced{AudioComplexity: ptr(5), FrameTransfer: ptr(0), CaptureFPS: ptr(60), HTTPSPort: ptr(8443), HTTPPort: ptr(0), WebRTCPort: ptr(40000)}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, a := range []Advanced{{AudioComplexity: ptr(11)}, {FrameTransfer: ptr(-1)}, {FrameTransfer: ptr(1001)}, {CaptureFPS: ptr(-1)},
		{HTTPSPort: ptr(0)}, {HTTPSPort: ptr(70000)}, {HTTPPort: ptr(-1)}, {WebRTCPort: ptr(65536)}, {HTTPSPort: ptr(8080), HTTPPort: ptr(8080)}} {
		if a.Validate() == nil {
			t.Errorf("%+v accepted", a)
		}
	}
	for _, d := range []Device{{AudioBitrate: ptr(5)}, {AudioBitrate: ptr(511)}} {
		if d.Validate() == nil {
			t.Errorf("%+v accepted", d)
		}
	}
	s := Default()
	s.Advanced.HTTPSPort = ptr(0)
	if s.Validate() == nil {
		t.Error("settings with a bad advanced value accepted")
	}
}

func TestPassphrase(t *testing.T) {
	for _, p := range []string{"12345678", `a"b\c'd e$f` + "`", strings.Repeat("x", 63)} {
		if err := ValidPassphrase(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"1234567", strings.Repeat("x", 64), "abcdefgh\n", "abcdefgh\x00", "pässwörd"} {
		if ValidPassphrase(p) == nil {
			t.Errorf("%q accepted", p)
		}
	}
}

func TestWPARender(t *testing.T) {
	d, err := NewWPAData(WiFi{Enabled: true, SSID: "IEEE", Security: SecWPA2}, "password", "DE")
	if err != nil {
		t.Fatal(err)
	}
	if d.PSKHex != "f42c6fc52df0ebef9ebb4b90b38a5f902e83fe1b135a70e23aed762e9710a12e" {
		t.Fatalf("psk %s (IEEE 802.11i test vector)", d.PSKHex)
	}
	out, err := RenderWPA(DefaultWPATemplate, d)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"country=DE\n", "ssid=49454545\n", "key_mgmt=WPA-PSK\n", "psk=f42c6fc5"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "password") {
		t.Error("WPA2 config contains the plain passphrase")
	}

	nasty := "a\"b\nc}\nnetwork={"
	d, err = NewWPAData(WiFi{Enabled: true, SSID: nasty, Security: SecWPA2WP3, Hidden: true}, `p"ss\word} x`, "")
	if err != nil {
		t.Fatal(err)
	}
	out, err = RenderWPA(DefaultWPATemplate, d)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "network={") != 1 || strings.Contains(out, "country=") || !strings.Contains(out, "scan_ssid=1") {
		t.Errorf("unexpected output:\n%s", out)
	}
	if !strings.Contains(out, "\tsae_password=\"p\"ss\\word} x\"\n") || !strings.Contains(out, "key_mgmt=WPA-PSK SAE") {
		t.Errorf("sae_password line:\n%s", out)
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(line, nasty) {
			t.Errorf("SSID leaked unescaped: %q", line)
		}
	}

	d, err = NewWPAData(WiFi{Enabled: true, SSID: "cafe", Security: SecOpen}, "", "US")
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := RenderWPA(DefaultWPATemplate, d); !strings.Contains(out, "key_mgmt=NONE") || strings.Contains(out, "psk=") {
		t.Errorf("open:\n%s", out)
	}
	if _, err := NewWPAData(WiFi{Enabled: true, SSID: "x", Security: SecWPA3}, "short", ""); err == nil {
		t.Error("short passphrase accepted")
	}
	if _, err := RenderWPA("{{.Missing}}", d); err == nil {
		t.Error("template with an unknown field accepted")
	}
}

func TestRenderNetwork(t *testing.T) {
	n := Network{Mode: ModeStatic, Address: "192.168.1.10", Prefix: 24, Gateway: "192.168.1.1", DNS: []string{"192.168.1.1"}, NTP: []string{"ntp.example.org", "192.0.2.5"}}
	if s := Interfaces(n); !strings.Contains(s, "iface eth0\n\tuse static\n\taddress 192.168.1.10/24\n\tgateway 192.168.1.1\n") || !strings.Contains(s, "iface wlan0\n\tuse blikvm-dhcp") {
		t.Errorf("interfaces:\n%s", s)
	}
	if s := Interfaces(Network{Mode: ModeDHCP}); !strings.Contains(s, "iface eth0\n\tuse blikvm-dhcp\n") {
		t.Errorf("dhcp interfaces:\n%s", s)
	}
	if UdhcpcConf(n) != "RESOLV_CONF=no\n" || UdhcpcConf(Network{Mode: ModeDHCP}) != "" {
		t.Error("udhcpc fragment")
	}
	if s := ResolvConf(n); !strings.Contains(s, "nameserver 192.168.1.1\n") {
		t.Error(s)
	}
	if s := NTPDConf(n); s != "NTPD_OPTS='-N -p ntp.example.org -p 192.0.2.5'\n" {
		t.Error(s)
	}
	if NTPDConf(Network{}) != "" {
		t.Error("empty ntp")
	}
	if s := SSHDConf(SSH{Disabled: true}); !strings.Contains(s, "ListenAddress=127.0.0.1") || !strings.Contains(s, "ListenAddress=::1") {
		t.Error(s)
	}
	if s := SSHDConf(SSH{PasswordLogin: true}); !strings.Contains(s, "PasswordAuthentication=yes") {
		t.Error(s)
	}
	if SSHDConf(SSH{}) != "" {
		t.Error("default ssh")
	}
	if shellQuote("a'b") != `'a'\''b'` {
		t.Error("quote")
	}
}

func TestImageTemplateMatches(t *testing.T) {
	b, err := os.ReadFile("../../../rootfs/overlay/etc/blikvm/wpa_supplicant.conf.tmpl")
	if err != nil {
		t.Skip(err)
	}
	if string(b) != DefaultWPATemplate {
		t.Fatal("rootfs/overlay/etc/blikvm/wpa_supplicant.conf.tmpl differs from DefaultWPATemplate")
	}
}

func TestDeviceHIDSettings(t *testing.T) {
	if err := (&Device{PasteLayout: ptr("de")}).Validate(); err != nil {
		t.Fatalf("de: %v", err)
	}
	if err := (&Device{PasteLayout: ptr("klingon")}).Validate(); err == nil {
		t.Fatal("unknown layout accepted")
	}
	if !(Device{}).NeedsGadget(Device{RemoteWakeup: ptr(false)}) {
		t.Fatal("remote wakeup change does not rebuild the gadget")
	}
	if (Device{}).NeedsGadget(Device{PasteLayout: ptr("fr")}) {
		t.Fatal("paste layout change rebuilds the gadget")
	}
}
