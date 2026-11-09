// Package sysconf defines the system settings that the web UI changes and
// the root helper applies, with their validation and the files rendered
// from them. blikvmd and the helper share it, and the helper validates
// everything again before it acts.
package sysconf

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
)

// Version is the settings file format version.
const Version = 1

// Settings is the content of /data/system/settings.json. It holds no secrets.
type Settings struct {
	Version int     `json:"version"`
	Network Network `json:"network"`
	Region  string  `json:"region"`
	WiFi    WiFi    `json:"wifi"`
	SSH     SSH     `json:"ssh"`
	Device  Device  `json:"device"`
}

// Network modes.
const (
	ModeDHCP   = "dhcp"
	ModeStatic = "static"
)

// Network is the wired network setup. Changes go through confirm-or-revert.
type Network struct {
	Hostname string   `json:"hostname"`
	Mode     string   `json:"mode"`
	Address  string   `json:"address,omitempty"`
	Prefix   int      `json:"prefix,omitempty"`
	Gateway  string   `json:"gateway,omitempty"`
	DNS      []string `json:"dns,omitempty"`
	NTP      []string `json:"ntp,omitempty"`
}

// Wi-Fi security modes.
const (
	SecOpen    = "open"
	SecWPA2    = "wpa2"
	SecWPA3    = "wpa3"
	SecWPA2WP3 = "wpa2-wpa3"
)

// WiFi is the Wi-Fi network. The passphrase is kept in Secrets.
type WiFi struct {
	Enabled  bool   `json:"enabled"`
	SSID     string `json:"ssid,omitempty"`
	Security string `json:"security,omitempty"`
	Hidden   bool   `json:"hidden,omitempty"`
}

// SSH holds the SSH server switches. The zero value is the default:
// SSH on, keys only.
type SSH struct {
	Disabled      bool `json:"disabled,omitempty"`
	PasswordLogin bool `json:"password_login,omitempty"`
}

// Device holds blikvmd settings that override /etc/blikvmd/config.toml.
// Nil means "use the configuration file".
type Device struct {
	ScreenTimeout    *int    `json:"screen_timeout,omitempty"`
	ScreenBrightness *int    `json:"screen_brightness,omitempty"`
	ScreenOn         *bool   `json:"screen_on,omitempty"`
	RelativeMouse    *bool   `json:"relative_mouse,omitempty"`
	VendorID         *uint16 `json:"vendor_id,omitempty"`
	ProductID        *uint16 `json:"product_id,omitempty"`
	ATX              *string `json:"atx,omitempty"`
	PasteLayout      *string `json:"paste_layout,omitempty"`
	RemoteWakeup     *bool   `json:"remote_wakeup,omitempty"`
}

// Secrets is the content of /data/system/secrets.json (root only).
type Secrets struct {
	WiFiPassphrase string `json:"wifi_passphrase,omitempty"`
}

// Default returns the settings of a new box.
func Default() Settings {
	return Settings{Version: Version, Network: Network{Mode: ModeDHCP}}
}

// Validate checks every field.
func (s *Settings) Validate() error {
	if s.Version != Version {
		return fmt.Errorf("unsupported settings version %d", s.Version)
	}
	if err := s.Network.Validate(); err != nil {
		return fmt.Errorf("network: %w", err)
	}
	if s.Region != "" && !ValidRegion(s.Region) {
		return fmt.Errorf("unknown region %q", s.Region)
	}
	if err := s.WiFi.Validate(); err != nil {
		return fmt.Errorf("wifi: %w", err)
	}
	if s.SSH.Disabled && s.SSH.PasswordLogin {
		return errors.New("ssh: password login needs SSH turned on")
	}
	if err := s.Device.Validate(); err != nil {
		return fmt.Errorf("device: %w", err)
	}
	return nil
}

// ValidHostname reports whether h is an RFC 1123 host name that fits the
// Linux limit of 64 bytes.
func ValidHostname(h string) bool {
	if h == "" || len(h) > 63 {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func validServerName(h string) bool {
	if len(h) > 253 {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || !ValidHostname(label) {
			return false
		}
	}
	return true
}

func unicastV4(a netip.Addr) bool {
	return a.Is4() && !a.IsLoopback() && !a.IsMulticast() && !a.IsUnspecified() && !a.IsLinkLocalUnicast() &&
		a != netip.AddrFrom4([4]byte{255, 255, 255, 255})
}

// Validate checks the network settings.
func (n *Network) Validate() error {
	if n.Hostname != "" && !ValidHostname(n.Hostname) {
		return errors.New("the host name may contain only letters, digits and '-' (and '.' between labels), up to 63 characters")
	}
	switch n.Mode {
	case ModeDHCP:
		if n.Address != "" || n.Prefix != 0 || n.Gateway != "" {
			return errors.New("address, prefix and gateway are only for a static setup")
		}
	case ModeStatic:
		a, err := netip.ParseAddr(n.Address)
		if err != nil || !unicastV4(a) || a.Zone() != "" {
			return fmt.Errorf("address %q is not a usable IPv4 address", n.Address)
		}
		if n.Prefix < 1 || n.Prefix > 32 {
			return errors.New("the prefix length must be between 1 and 32")
		}
		pfx := netip.PrefixFrom(a, n.Prefix).Masked()
		if n.Prefix <= 30 && (a == pfx.Addr() || a == lastAddr(pfx)) {
			return fmt.Errorf("%s is the network or broadcast address of %s", a, pfx)
		}
		if n.Gateway != "" {
			g, err := netip.ParseAddr(n.Gateway)
			if err != nil || !unicastV4(g) || g.Zone() != "" {
				return fmt.Errorf("gateway %q is not a usable IPv4 address", n.Gateway)
			}
			if g == a {
				return errors.New("the gateway must not be the address itself")
			}
			if n.Prefix < 32 && !pfx.Contains(g) {
				return fmt.Errorf("gateway %s is not in %s", g, pfx)
			}
		}
	default:
		return errors.New(`mode must be "dhcp" or "static"`)
	}
	if len(n.DNS) > 3 {
		return errors.New("at most 3 DNS servers")
	}
	for _, d := range n.DNS {
		a, err := netip.ParseAddr(d)
		if err != nil || a.Zone() != "" || a.IsUnspecified() || a.IsMulticast() {
			return fmt.Errorf("DNS server %q is not an IP address", d)
		}
	}
	if len(n.NTP) > 4 {
		return errors.New("at most 4 NTP servers")
	}
	for _, s := range n.NTP {
		if a, err := netip.ParseAddr(s); err == nil {
			if a.Zone() != "" || a.IsUnspecified() || a.IsMulticast() {
				return fmt.Errorf("NTP server %q is not usable", s)
			}
			continue
		}
		if !validServerName(s) {
			return fmt.Errorf("NTP server %q is not an IP address or host name", s)
		}
	}
	return nil
}

func lastAddr(p netip.Prefix) netip.Addr {
	b := p.Addr().As4()
	host := uint32(1)<<(32-p.Bits()) - 1
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	v |= host
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// Validate checks the Wi-Fi settings without the passphrase.
func (w *WiFi) Validate() error {
	if !w.Enabled {
		if w.SSID != "" && !validSSID(w.SSID) {
			return errors.New("the SSID must be 1 to 32 bytes of UTF-8")
		}
		return nil
	}
	if !validSSID(w.SSID) {
		return errors.New("the SSID must be 1 to 32 bytes of UTF-8")
	}
	switch w.Security {
	case SecOpen, SecWPA2, SecWPA3, SecWPA2WP3:
	default:
		return errors.New(`security must be "open", "wpa2", "wpa3" or "wpa2-wpa3"`)
	}
	return nil
}

func validSSID(s string) bool {
	return len(s) >= 1 && len(s) <= 32 && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// ValidPassphrase checks a WPA passphrase: 8 to 63 printable ASCII
// characters, as IEEE 802.11 requires. Printable ASCII is also what
// wpa_supplicant reads safely between quotes.
func ValidPassphrase(p string) error {
	if len(p) < 8 || len(p) > 63 {
		return errors.New("the Wi-Fi passphrase must have 8 to 63 characters")
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] > 0x7e {
			return errors.New("the Wi-Fi passphrase may contain only printable ASCII characters")
		}
	}
	return nil
}

// ATX modes the UI may choose.
var atxModes = map[string]bool{"enabled": true, "disabled": true, "dry-run": true}

// Validate checks the device overrides.
func (d *Device) Validate() error {
	if v := d.ScreenTimeout; v != nil && (*v < 0 || *v > 24*3600) {
		return errors.New("the screen timeout must be between 0 (never) and 86400 seconds")
	}
	if v := d.ScreenBrightness; v != nil && (*v < 5 || *v > 100) {
		return errors.New("the screen brightness must be between 5 and 100 percent")
	}
	if v := d.VendorID; v != nil && *v == 0 {
		return errors.New("the USB vendor ID must not be 0")
	}
	if v := d.ProductID; v != nil && *v == 0 {
		return errors.New("the USB product ID must not be 0")
	}
	if v := d.ATX; v != nil && !atxModes[*v] {
		return errors.New(`atx must be "enabled", "dry-run" or "disabled"`)
	}
	if v := d.PasteLayout; v != nil {
		if _, ok := hid.LayoutByID(*v); !ok {
			return fmt.Errorf("unknown paste layout %q", *v)
		}
	}
	return nil
}

// NeedsGadget reports whether going from d to n changes the USB gadget.
func (d Device) NeedsGadget(n Device) bool {
	return !eqPtr(d.RelativeMouse, n.RelativeMouse) || !eqPtr(d.VendorID, n.VendorID) || !eqPtr(d.ProductID, n.ProductID) ||
		!eqPtr(d.RemoteWakeup, n.RemoteWakeup)
}

func eqPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Decode parses settings JSON strictly and validates it.
func Decode(b []byte) (Settings, error) {
	var s Settings
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Settings{}, err
	}
	if dec.More() {
		return Settings{}, errors.New("trailing data")
	}
	if err := s.Validate(); err != nil {
		return Settings{}, err
	}
	return s, nil
}

// Load reads and validates a settings file. A missing file gives the defaults.
func Load(path string) (Settings, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return Default(), err
	}
	s, err := Decode(b)
	if err != nil {
		return Default(), fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// LoadSecrets reads the secrets file. A missing file gives no secrets.
func LoadSecrets(path string) (Secrets, error) {
	var s Secrets
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Secrets{}, fmt.Errorf("%s: %w", path, err)
	}
	if s.WiFiPassphrase != "" {
		if err := ValidPassphrase(s.WiFiPassphrase); err != nil {
			return Secrets{}, fmt.Errorf("%s: %w", path, err)
		}
	}
	return s, nil
}

// WriteFile writes data to path atomically with the given mode, owner
// uid and group gid (-1 keeps them), and syncs the file and directory.
func WriteFile(path string, data []byte, mode os.FileMode, uid, gid int) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if uid >= 0 || gid >= 0 {
		if err := tmp.Chown(uid, gid); err != nil {
			tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return SyncDir(dir)
}

// SyncDir fsyncs a directory so that a rename in it is durable.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Marshal encodes v as indented JSON with a final newline.
func Marshal(v any) []byte {
	b, _ := json.MarshalIndent(v, "", "  ")
	return append(b, '\n')
}
