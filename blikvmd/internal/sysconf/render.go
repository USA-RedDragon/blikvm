package sysconf

import (
	"bytes"
	"crypto/pbkdf2"
	"crypto/sha1" //nolint:gosec // WPA-PSK is PBKDF2-HMAC-SHA1 by the 802.11 standard
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"text/template"
)

// Interfaces renders /etc/network/interfaces for ifupdown-ng.
func Interfaces(n Network) string {
	var b strings.Builder
	b.WriteString("auto lo\niface lo inet loopback\n\nauto eth0\niface eth0\n")
	if n.Mode == ModeStatic {
		fmt.Fprintf(&b, "\tuse static\n\taddress %s/%d\n", n.Address, n.Prefix)
		if n.Gateway != "" {
			fmt.Fprintf(&b, "\tgateway %s\n", n.Gateway)
		}
	} else {
		b.WriteString("\tuse blikvm-dhcp\n")
	}
	b.WriteString("\niface wlan0\n\tuse blikvm-dhcp\n")
	return b.String()
}

// OwnDNS reports whether /run/resolv.conf comes from the settings instead
// of DHCP.
func OwnDNS(n Network) bool { return n.Mode == ModeStatic || len(n.DNS) > 0 }

// ResolvConf renders resolv.conf for the configured DNS servers.
func ResolvConf(n Network) string {
	var b strings.Builder
	b.WriteString("# written by blikvmd from /data/system/settings.yaml\n")
	for _, d := range n.DNS {
		fmt.Fprintf(&b, "nameserver %s\n", d)
	}
	return b.String()
}

// shellQuote quotes s for a POSIX shell. Values are validated before they
// get here; quoting is a second line of defense.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// UdhcpcConf renders the fragment that /etc/udhcpc/udhcpc.conf sources.
func UdhcpcConf(n Network) string {
	if OwnDNS(n) {
		return "RESOLV_CONF=no\n"
	}
	return ""
}

// NTPDConf renders the fragment that /etc/conf.d/ntpd sources.
func NTPDConf(n Network) string {
	if len(n.NTP) == 0 {
		return ""
	}
	args := []string{"-N"}
	for _, s := range n.NTP {
		args = append(args, "-p", s)
	}
	return "NTPD_OPTS=" + shellQuote(strings.Join(args, " ")) + "\n"
}

// SSHDConf renders the fragment that /etc/conf.d/sshd sources.
func SSHDConf(s SSH) string {
	var args []string
	switch {
	case s.Disabled:
		args = []string{"-o", "ListenAddress=127.0.0.1", "-o", "ListenAddress=::1"}
	case s.PasswordLogin:
		args = []string{"-o", "AuthenticationMethods=any", "-o", "PasswordAuthentication=yes"}
	default:
		return ""
	}
	return "command_args=" + shellQuote(strings.Join(args, " ")) + "\n"
}

// DefaultWPATemplate is the built-in wpa_supplicant.conf template. The image
// installs it as /etc/blikvm/wpa_supplicant.conf.tmpl.
const DefaultWPATemplate = `ctrl_interface=/run/wpa_supplicant
update_config=0
{{- if .Country}}
country={{.Country}}
{{- end}}

network={
	ssid={{.SSIDHex}}
{{- if .Hidden}}
	scan_ssid=1
{{- end}}
{{- if eq .Security "open"}}
	key_mgmt=NONE
{{- else if eq .Security "wpa2"}}
	key_mgmt=WPA-PSK
	psk={{.PSKHex}}
{{- else if eq .Security "wpa3"}}
	key_mgmt=SAE
	sae_password={{.PassphraseQuoted}}
	ieee80211w=2
{{- else}}
	key_mgmt=WPA-PSK SAE
	psk={{.PSKHex}}
	sae_password={{.PassphraseQuoted}}
	ieee80211w=1
{{- end}}
}
`

// WPAData is what a wpa_supplicant.conf template gets. Every field is safe
// to write into the file as it is.
type WPAData struct {
	// SSIDHex is the SSID as hex digits, the unquoted form wpa_supplicant reads.
	SSIDHex  string
	Security string
	Hidden   bool
	// PSKHex is the WPA2 pre-shared key (PBKDF2 of passphrase and SSID) as 64 hex digits.
	PSKHex string
	// PassphraseQuoted is the passphrase in double quotes, for sae_password.
	PassphraseQuoted string
	// Country is the regulatory domain or "".
	Country string
}

// NewWPAData builds the template data from validated settings.
func NewWPAData(w WiFi, passphrase, country string) (WPAData, error) {
	if err := w.Validate(); err != nil {
		return WPAData{}, err
	}
	if !w.Enabled {
		return WPAData{}, errors.New("wifi is off")
	}
	if country != "" && (!ValidRegion(country) || country == "00") {
		country = ""
	}
	d := WPAData{SSIDHex: hex.EncodeToString([]byte(w.SSID)), Security: w.Security, Hidden: w.Hidden, Country: country}
	if w.Security == SecOpen {
		return d, nil
	}
	if err := ValidPassphrase(passphrase); err != nil {
		return WPAData{}, err
	}
	psk, err := pbkdf2.Key(sha1.New, passphrase, []byte(w.SSID), 4096, 32)
	if err != nil {
		return WPAData{}, err
	}
	d.PSKHex = hex.EncodeToString(psk)
	d.PassphraseQuoted = `"` + passphrase + `"`
	return d, nil
}

// RenderWPA renders tmpl with d. The result is refused if it has a NUL or
// a carriage return, which no valid template output contains.
func RenderWPA(tmpl string, d WPAData) (string, error) {
	t, err := template.New("wpa").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", fmt.Errorf("wpa_supplicant template: %w", err)
	}
	var b bytes.Buffer
	if err := t.Execute(&b, d); err != nil {
		return "", fmt.Errorf("wpa_supplicant template: %w", err)
	}
	if bytes.ContainsAny(b.Bytes(), "\x00\r") {
		return "", errors.New("wpa_supplicant template produced a NUL or carriage return")
	}
	return b.String(), nil
}
