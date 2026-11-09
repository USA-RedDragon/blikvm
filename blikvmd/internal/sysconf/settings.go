// Package sysconf defines the system settings that the web UI changes and
// the root helper applies, with their validation and the files rendered
// from them. blikvmd and the helper share it, and the helper validates
// everything again before it acts.
package sysconf

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
	"github.com/goccy/go-yaml"
)

// Version is the settings file format version.
const Version = 1

// Settings is the content of /data/system/settings.yaml. It holds no secrets.
type Settings struct {
	Version  int      `json:"version" yaml:"version"`
	Network  Network  `json:"network" yaml:"network"`
	Region   string   `json:"region" yaml:"region"`
	WiFi     WiFi     `json:"wifi" yaml:"wifi"`
	SSH      SSH      `json:"ssh" yaml:"ssh"`
	Device   Device   `json:"device" yaml:"device"`
	Advanced Advanced `json:"advanced" yaml:"advanced"`
}

// Network modes.
const (
	ModeDHCP   = "dhcp"
	ModeStatic = "static"
)

// Network is the wired network setup. Changes go through confirm-or-revert.
type Network struct {
	Hostname string   `json:"hostname" yaml:"hostname"`
	Mode     string   `json:"mode" yaml:"mode"`
	Address  string   `json:"address,omitempty" yaml:"address,omitempty"`
	Prefix   int      `json:"prefix,omitempty" yaml:"prefix,omitempty"`
	Gateway  string   `json:"gateway,omitempty" yaml:"gateway,omitempty"`
	DNS      []string `json:"dns,omitempty" yaml:"dns,omitempty"`
	NTP      []string `json:"ntp,omitempty" yaml:"ntp,omitempty"`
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
	Enabled  bool   `json:"enabled" yaml:"enabled"`
	SSID     string `json:"ssid,omitempty" yaml:"ssid,omitempty"`
	Security string `json:"security,omitempty" yaml:"security,omitempty"`
	Hidden   bool   `json:"hidden,omitempty" yaml:"hidden,omitempty"`
}

// SSH holds the SSH server switches. The zero value is the default:
// SSH on, keys only.
type SSH struct {
	Disabled      bool `json:"disabled,omitempty" yaml:"disabled,omitempty"`
	PasswordLogin bool `json:"password_login,omitempty" yaml:"password_login,omitempty"`
}

// Device holds blikvmd settings that override the built-in defaults (and
// the developer override file). Nil means "use the default".
type Device struct {
	ScreenTimeout    *int    `json:"screen_timeout,omitempty" yaml:"screen_timeout,omitempty"`
	ScreenBrightness *int    `json:"screen_brightness,omitempty" yaml:"screen_brightness,omitempty"`
	ScreenOn         *bool   `json:"screen_on,omitempty" yaml:"screen_on,omitempty"`
	RelativeMouse    *bool   `json:"relative_mouse,omitempty" yaml:"relative_mouse,omitempty"`
	VendorID         *uint16 `json:"vendor_id,omitempty" yaml:"vendor_id,omitempty"`
	ProductID        *uint16 `json:"product_id,omitempty" yaml:"product_id,omitempty"`
	ATX              *string `json:"atx,omitempty" yaml:"atx,omitempty"`
	PasteLayout      *string `json:"paste_layout,omitempty" yaml:"paste_layout,omitempty"`
	RemoteWakeup     *bool   `json:"remote_wakeup,omitempty" yaml:"remote_wakeup,omitempty"`
	AudioEnabled     *bool   `json:"audio_enabled,omitempty" yaml:"audio_enabled,omitempty"`
	AudioBitrate     *int    `json:"audio_bitrate,omitempty" yaml:"audio_bitrate,omitempty"`
}

// Advanced holds blikvmd settings that are rarely changed. Nil means "use
// the default". Durations are in milliseconds.
type Advanced struct {
	AudioComplexity *int `json:"audio_complexity,omitempty" yaml:"audio_complexity,omitempty"`
	FrameTransfer   *int `json:"frame_transfer_ms,omitempty" yaml:"frame_transfer_ms,omitempty"`
	CaptureFPS      *int `json:"capture_fps,omitempty" yaml:"capture_fps,omitempty"`
	HTTPSPort       *int `json:"https_port,omitempty" yaml:"https_port,omitempty"`
	// HTTPPort is the plain HTTP redirect port; 0 turns the redirect off.
	HTTPPort *int `json:"http_port,omitempty" yaml:"http_port,omitempty"`
	// WebRTCPort is the UDP port of WebRTC; 0 uses a random port per session.
	WebRTCPort *int `json:"webrtc_udp_port,omitempty" yaml:"webrtc_udp_port,omitempty"`
}

// Secrets is the content of /data/system/secrets.yaml (root only).
type Secrets struct {
	WiFiPassphrase string `json:"wifi_passphrase,omitempty" yaml:"wifi_passphrase,omitempty"`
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
	if err := s.Advanced.Validate(); err != nil {
		return fmt.Errorf("advanced: %w", err)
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
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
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
		if err := n.validateStatic(); err != nil {
			return err
		}
	default:
		return errors.New(`mode must be "dhcp" or "static"`)
	}
	return n.validateServers()
}

// validateStatic checks the address, prefix and gateway of a static setup.
func (n *Network) validateStatic() error {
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
	if n.Gateway == "" {
		return nil
	}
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
	return nil
}

// validateServers checks the DNS and NTP servers.
func (n *Network) validateServers() error {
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
	binary.BigEndian.PutUint32(b[:], binary.BigEndian.Uint32(b[:])|host)
	return netip.AddrFrom4(b)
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

// validATXMode reports whether m is an ATX mode the UI may choose.
func validATXMode(m string) bool {
	switch m {
	case "enabled", "disabled", "dry-run":
		return true
	}
	return false
}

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
	if v := d.ATX; v != nil && !validATXMode(*v) {
		return errors.New(`atx must be "enabled", "dry-run" or "disabled"`)
	}
	if v := d.PasteLayout; v != nil {
		if _, ok := hid.LayoutByID(*v); !ok {
			return fmt.Errorf("unknown paste layout %q", *v)
		}
	}
	if v := d.AudioBitrate; v != nil && (*v < 6 || *v > 510) {
		return errors.New("the audio bit rate must be between 6 and 510 kbit/s")
	}
	return nil
}

// Validate checks the advanced settings.
func (a *Advanced) Validate() error {
	if v := a.AudioComplexity; v != nil && (*v < 0 || *v > 10) {
		return errors.New("the audio complexity must be between 0 and 10")
	}
	if v := a.FrameTransfer; v != nil && (*v < 0 || *v > 1000) {
		return errors.New("the frame transfer time must be between 0 (off) and 1000 ms")
	}
	if v := a.CaptureFPS; v != nil && (*v < 0 || *v > 240) {
		return errors.New("the capture rate must be between 0 (the highest the device offers) and 240")
	}
	if v := a.HTTPSPort; v != nil && (*v < 1 || *v > 65535) {
		return errors.New("the HTTPS port must be between 1 and 65535")
	}
	if v := a.HTTPPort; v != nil && (*v < 0 || *v > 65535) {
		return errors.New("the HTTP port must be between 0 (off) and 65535")
	}
	if v := a.WebRTCPort; v != nil && (*v < 0 || *v > 65535) {
		return errors.New("the WebRTC UDP port must be between 0 (random) and 65535")
	}
	if a.HTTPSPort != nil && a.HTTPPort != nil && *a.HTTPSPort == *a.HTTPPort {
		return errors.New("the HTTPS and HTTP ports must differ")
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

// DecodeYAML decodes b into v and rejects keys that v has no field for.
// The error is one line, with the line and column of the problem.
func DecodeYAML(b []byte, v any) error {
	if err := yaml.UnmarshalWithOptions(b, v, yaml.Strict()); err != nil {
		return errors.New(yaml.FormatError(err, false, false))
	}
	return nil
}

// DecodeJSON decodes b into v and rejects fields that v does not have.
// Only the conversion of the JSON files of earlier builds uses it.
func DecodeJSON(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

// Decode parses settings YAML strictly and validates it.
func Decode(b []byte) (Settings, error) {
	return decode(b, DecodeYAML)
}

// DecodeLegacy parses the settings JSON of earlier builds strictly and
// validates it.
func DecodeLegacy(b []byte) (Settings, error) {
	return decode(b, DecodeJSON)
}

func decode(b []byte, dec func([]byte, any) error) (Settings, error) {
	var s Settings
	if err := dec(b, &s); err != nil {
		return Settings{}, err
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

// DecodeSecrets parses secrets YAML strictly and validates it.
func DecodeSecrets(b []byte) (Secrets, error) {
	return decodeSecrets(b, DecodeYAML)
}

// DecodeLegacySecrets parses the secrets JSON of earlier builds.
func DecodeLegacySecrets(b []byte) (Secrets, error) {
	return decodeSecrets(b, DecodeJSON)
}

func decodeSecrets(b []byte, dec func([]byte, any) error) (Secrets, error) {
	var s Secrets
	if err := dec(b, &s); err != nil {
		return Secrets{}, err
	}
	if s.WiFiPassphrase != "" {
		if err := ValidPassphrase(s.WiFiPassphrase); err != nil {
			return Secrets{}, err
		}
	}
	return s, nil
}

// LoadSecrets reads the secrets file. A missing file gives no secrets.
func LoadSecrets(path string) (Secrets, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Secrets{}, nil
	}
	if err != nil {
		return Secrets{}, err
	}
	s, err := DecodeSecrets(b)
	if err != nil {
		return Secrets{}, fmt.Errorf("%s: %w", path, err)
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

// Marshal encodes v as YAML.
func Marshal(v any) []byte {
	b, err := yaml.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("sysconf: encoding %T: %v", v, err))
	}
	return b
}
