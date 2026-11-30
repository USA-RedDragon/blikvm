package helper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/jpegq"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sshkeys"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
)

// Helper holds the root-side state. Mutating ops run one at a time under mu.
type Helper struct {
	paths Paths
	os    OS
	log   *slog.Logger
	now   func() time.Time
	// afterFunc is time.AfterFunc; tests replace it.
	afterFunc func(time.Duration, func()) stopper
	// SettingsGID is the group that may read settings.yaml (blikvmd), or -1.
	SettingsGID int

	mu          sync.Mutex
	pending     *Pending
	revertTimer stopper
	// netGen counts network changes and reverts, so that a delayed apply
	// of an older one does nothing.
	netGen uint64

	chkMu sync.Mutex
	limit backoff

	freeBytesFn func() int64

	updMu  sync.Mutex
	update UpdateStatus

	jpegMu sync.Mutex
	// OpenJPEGPort opens the capture chip's HID interface; nil opens the
	// real one. Tests replace it.
	OpenJPEGPort func() (jpegq.PortCloser, error)
}

type stopper interface{ Stop() bool }

// New returns a helper for the system under paths.
func New(paths Paths, o OS, log *slog.Logger) *Helper {
	h := &Helper{paths: paths, os: o, log: log, now: time.Now, SettingsGID: -1}
	h.limit.now = func() time.Time { return h.now() }
	h.afterFunc = func(d time.Duration, f func()) stopper { return time.AfterFunc(d, f) }
	h.update.State = UpdIdle
	return h
}

// Start resumes a pending network change after a helper restart. The
// revert timer that it arms keeps the values of ctx but not its
// cancellation.
func (h *Helper) Start(ctx context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.resumePending(ctx)
}

// opError is an error with a protocol code.
type opError struct {
	code string
	err  error
}

func (e opError) Error() string { return e.err.Error() }
func (e opError) Unwrap() error { return e.err }

func invalid(err error) error { return opError{CodeInvalid, err} }
func invalidf(f string, a ...any) error {
	return opError{CodeInvalid, fmt.Errorf(f, a...)}
}
func busyf(f string, a ...any) error     { return opError{CodeBusy, fmt.Errorf(f, a...)} }
func notFoundf(f string, a ...any) error { return opError{CodeNotFound, fmt.Errorf(f, a...)} }

func (h *Helper) settings() (sysconf.Settings, error) {
	return sysconf.Load(h.paths.P(SettingsFile))
}

func (h *Helper) saveSettings(s sysconf.Settings) error {
	s.Version = sysconf.Version
	if err := s.Validate(); err != nil {
		return invalid(err)
	}
	if err := os.MkdirAll(h.paths.P(SystemDir), 0o755); err != nil {
		return err
	}
	return h.writeFile(h.paths.P(SettingsFile), sysconf.Marshal(s), 0o640, -1, h.SettingsGID)
}

func (h *Helper) secrets() (sysconf.Secrets, error) {
	return sysconf.LoadSecrets(h.paths.P(SecretsFile))
}

func (h *Helper) saveSecrets(s sysconf.Secrets) error {
	return h.writeFile(h.paths.P(SecretsFile), sysconf.Marshal(s), 0o600, -1, -1)
}

func (h *Helper) keysFile() (string, error) {
	u, err := h.adminUser()
	if err != nil {
		return "", err
	}
	return h.paths.P(filepath.Join(KeysDir, u)), nil
}

func (h *Helper) get() GetResult {
	var r GetResult
	s, err := h.settings()
	if err != nil {
		r.Errors = append(r.Errors, err.Error())
	}
	r.Settings = s
	if sec, err := h.secrets(); err == nil {
		r.WiFiHasSecret = sec.WiFiPassphrase != ""
	}
	r.Pending = h.pending
	if u, err := h.adminUser(); err == nil {
		r.Admin = u
	}
	if f, err := h.keysFile(); err == nil {
		r.Keys, r.BadKeyLines, err = sshkeys.Read(f)
		if err != nil {
			r.Errors = append(r.Errors, err.Error())
		}
	}
	if r.Keys == nil {
		r.Keys = []sshkeys.Key{}
	}
	r.WiFiTemplate = "built-in"
	if _, ok := h.wpaOverride(); ok {
		r.WiFiTemplate = WPAOverride
	}
	return r
}

// trustedFile reports whether path is a regular root-owned file that only
// root can write, and returns its content.
func trustedFile(path string) ([]byte, bool) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o022 != 0 {
		return nil, false
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != 0 {
		return nil, false
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) > 64<<10 {
		return nil, false
	}
	return b, true
}

func (h *Helper) wpaOverride() (string, bool) {
	b, ok := trustedFile(h.paths.P(WPAOverride))
	return string(b), ok
}

func (h *Helper) wpaTemplate() string {
	if t, ok := h.wpaOverride(); ok {
		return t
	}
	if b, err := os.ReadFile(h.paths.P(WPATemplate)); err == nil {
		return string(b)
	}
	return sysconf.DefaultWPATemplate
}

// renderWiFi writes /run/blikvm/wpa_supplicant.conf for the settings, or
// removes it when Wi-Fi is off. It reports whether Wi-Fi is configured.
func (h *Helper) renderWiFi(s sysconf.Settings) (bool, error) {
	if !s.WiFi.Enabled {
		off := ""
		if s.WiFi.SSID != "" {
			off = "Wi-Fi is turned off in the settings\n"
		}
		if err := h.writeRun(RunWiFiOff, off, 0o644); err != nil {
			return false, err
		}
		return false, h.writeRun(RunWPA, "", 0)
	}
	if err := h.writeRun(RunWiFiOff, "", 0); err != nil {
		return false, err
	}
	sec, err := h.secrets()
	if err != nil {
		return false, err
	}
	d, err := sysconf.NewWPAData(s.WiFi, sec.WiFiPassphrase, s.Region)
	if err != nil {
		return false, err
	}
	out, err := sysconf.RenderWPA(h.wpaTemplate(), d)
	if err != nil {
		return false, err
	}
	return true, h.writeRun(RunWPA, out, 0o600)
}

// later returns f bound to ctx without its cancellation, for work that runs
// after the response is sent and must not stop when the request ends.
func later(ctx context.Context, f func(context.Context)) func() {
	ctx = context.WithoutCancel(ctx)
	return func() { f(ctx) }
}

func (h *Helper) restartWiFi(ctx context.Context) {
	if _, err := h.os.Run(ctx, nil, "/sbin/rc-service", "blikvm-wifi", "restart"); err != nil {
		h.log.Warn("restarting Wi-Fi", "err", err)
	}
}

func (h *Helper) setWiFi(ctx context.Context, a SetWiFiArgs) (func(), error) {
	if err := a.WiFi.Validate(); err != nil {
		return nil, invalid(err)
	}
	s, err := h.settings()
	if err != nil {
		return nil, err
	}
	sec, err := h.secrets()
	if err != nil {
		return nil, err
	}
	if a.Passphrase != nil {
		if *a.Passphrase != "" {
			if err := sysconf.ValidPassphrase(*a.Passphrase); err != nil {
				return nil, invalid(err)
			}
		}
		sec.WiFiPassphrase = *a.Passphrase
	}
	if a.WiFi.Enabled && a.WiFi.Security != sysconf.SecOpen && sec.WiFiPassphrase == "" {
		return nil, invalidf("this network needs a passphrase")
	}
	if a.WiFi.Enabled {
		if _, err := sysconf.NewWPAData(a.WiFi, sec.WiFiPassphrase, s.Region); err != nil {
			return nil, invalid(err)
		}
	}
	if a.WiFi.Security == sysconf.SecOpen {
		sec.WiFiPassphrase = ""
	}
	s.WiFi = a.WiFi
	if err := h.saveSecrets(sec); err != nil {
		return nil, err
	}
	if err := h.saveSettings(s); err != nil {
		return nil, err
	}
	if _, err := h.renderWiFi(s); err != nil {
		return nil, err
	}
	h.log.Info("wifi settings changed", "enabled", s.WiFi.Enabled, "security", s.WiFi.Security)
	return later(ctx, h.restartWiFi), nil
}

// applyRegion sets the kernel's regulatory domain. No region means the
// world domain 00, also on boxes whose older boot script still passes a
// country on the kernel command line.
func (h *Helper) applyRegion(ctx context.Context, region string) error {
	if region == "" {
		region = "00"
	}
	if !sysconf.ValidRegion(region) {
		return invalidf("unknown region %q", region)
	}
	_, err := h.os.Run(ctx, nil, "/usr/sbin/iw", "reg", "set", region)
	return err
}

// setRegion saves and applies the region. It reports whether Wi-Fi is
// configured and so must restart to use the new region.
func (h *Helper) setRegion(ctx context.Context, a SetRegionArgs) (bool, error) {
	if a.Region != "" && !sysconf.ValidRegion(a.Region) {
		return false, invalidf("unknown region %q", a.Region)
	}
	s, err := h.settings()
	if err != nil {
		return false, err
	}
	s.Region = a.Region
	if err := h.saveSettings(s); err != nil {
		return false, err
	}
	if err := h.applyRegion(ctx, a.Region); err != nil {
		h.log.Warn("iw reg set failed; the region is saved and applied at the next boot", "err", err)
	}
	wifi, err := h.renderWiFi(s)
	if err != nil {
		h.log.Warn("wifi config", "err", err)
	}
	h.log.Info("region changed", "region", a.Region)
	return wifi, nil
}

func (h *Helper) setSSH(ctx context.Context, a SetSSHArgs) (func(), error) {
	if a.SSH.Disabled && a.SSH.PasswordLogin {
		return nil, invalidf("password login needs SSH turned on")
	}
	if err := h.requirePassword(ctx, a.Current); err != nil {
		return nil, err
	}
	s, err := h.settings()
	if err != nil {
		return nil, err
	}
	s.SSH = a.SSH
	if err := h.saveSettings(s); err != nil {
		return nil, err
	}
	if err := h.writeRun(RunSSHD, sysconf.SSHDConf(s.SSH), 0o644); err != nil {
		return nil, err
	}
	h.log.Warn("ssh settings changed", "disabled", s.SSH.Disabled, "password_login", s.SSH.PasswordLogin)
	return later(ctx, func(ctx context.Context) {
		if _, err := h.os.Run(ctx, nil, "/sbin/rc-service", "sshd", "restart"); err != nil {
			h.log.Error("restarting sshd", "err", err)
		}
	}), nil
}

func (h *Helper) writeKeys(keys []sshkeys.Key, kept []string) error {
	f, err := h.keysFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	return h.writeFile(f, sshkeys.Format(keys, kept), 0o644, 0, 0)
}

func (h *Helper) addKey(ctx context.Context, a AddKeyArgs) error {
	k, err := sshkeys.Parse(a.Key)
	if err != nil {
		return invalid(err)
	}
	if err := h.requirePassword(ctx, a.Current); err != nil {
		return err
	}
	f, err := h.keysFile()
	if err != nil {
		return err
	}
	keys, kept, err := sshkeys.ReadKept(f)
	if err != nil {
		return err
	}
	if keys, err = sshkeys.Add(keys, k); err != nil {
		return invalid(err)
	}
	h.log.Warn("ssh key added", "fingerprint", k.Fingerprint, "type", k.Type, "comment", k.Comment)
	return h.writeKeys(keys, kept)
}

func (h *Helper) removeKey(ctx context.Context, a RemoveKeyArgs) error {
	if err := h.requirePassword(ctx, a.Current); err != nil {
		return err
	}
	f, err := h.keysFile()
	if err != nil {
		return err
	}
	keys, kept, err := sshkeys.ReadKept(f)
	if err != nil {
		return err
	}
	if keys, err = sshkeys.Remove(keys, a.Fingerprint); err != nil {
		return opError{CodeNotFound, err}
	}
	h.log.Warn("ssh key removed", "fingerprint", a.Fingerprint)
	return h.writeKeys(keys, kept)
}

// ImportKeys adds the valid keys from an authorized_keys file, for example
// one that the owner put on the boot partition. It returns how many keys
// were added and how many lines were refused.
func (h *Helper) ImportKeys(path string) (added, bad int, err error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, 0, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 256<<10 {
		return 0, 0, errors.New("not a regular file of at most 256 KiB")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, err
	}
	in, bad := sshkeys.ParseAll(b)
	f, err := h.keysFile()
	if err != nil {
		return 0, bad, err
	}
	keys, kept, err := sshkeys.ReadKept(f)
	if err != nil {
		return 0, bad, err
	}
	for _, k := range in {
		var e error
		if keys, e = sshkeys.Add(keys, k); e == nil {
			added++
			h.log.Warn("ssh key imported", "fingerprint", k.Fingerprint, "type", k.Type, "comment", k.Comment)
		}
	}
	if added > 0 {
		err = h.writeKeys(keys, kept)
	}
	return added, bad, err
}

func (h *Helper) setDevice(ctx context.Context, a SetDeviceArgs) (SetDeviceResult, func(), error) {
	if err := a.Device.Validate(); err != nil {
		return SetDeviceResult{}, nil, invalid(err)
	}
	s, err := h.settings()
	if err != nil {
		return SetDeviceResult{}, nil, err
	}
	gadget := s.Device.NeedsGadget(a.Device)
	s.Device = a.Device
	if err := h.saveSettings(s); err != nil {
		return SetDeviceResult{}, nil, err
	}
	h.log.Info("device settings changed; restarting blikvmd", "gadget", gadget)
	return SetDeviceResult{Restart: true, Gadget: gadget}, later(ctx, func(ctx context.Context) { h.restartDaemon(ctx, gadget) }), nil
}

func (h *Helper) setAdvanced(ctx context.Context, a SetAdvancedArgs) (SetDeviceResult, func(), error) {
	if err := a.Advanced.Validate(); err != nil {
		return SetDeviceResult{}, nil, invalid(err)
	}
	s, err := h.settings()
	if err != nil {
		return SetDeviceResult{}, nil, err
	}
	s.Advanced = a.Advanced
	if err := h.saveSettings(s); err != nil {
		return SetDeviceResult{}, nil, err
	}
	h.log.Info("advanced settings changed; restarting blikvmd")
	return SetDeviceResult{Restart: true}, later(ctx, func(ctx context.Context) { h.restartDaemon(ctx, false) }), nil
}

func (h *Helper) restartDaemon(ctx context.Context, gadget bool) {
	rc := func(args ...string) {
		if _, err := h.os.Run(ctx, nil, "/sbin/rc-service", args...); err != nil {
			h.log.Error("rc-service", "args", args, "err", err)
		}
	}
	if !gadget {
		rc("blikvmd", "restart")
		return
	}
	rc("blikvmd", "stop")
	rc("blikvmd-gadget", "restart")
	rc("blikvmd", "start")
}

func (h *Helper) power(ctx context.Context, a ConfirmArgs, cmd string) (func(), error) {
	if !a.Confirm {
		return nil, invalidf("confirmation required")
	}
	h.log.Warn("power request from the web UI", "command", cmd)
	return later(ctx, func(ctx context.Context) {
		if _, err := h.os.Run(ctx, nil, cmd); err != nil {
			h.log.Error(cmd, "err", err)
		}
	}), nil
}

// factoryReset marks /data for formatting at the next boot and reboots.
// The marker file is the point of no return; blikvm-data does the rest.
func (h *Helper) factoryReset(ctx context.Context, a FactoryResetArgs) (func(), error) {
	if a.Confirm != FactoryResetWord {
		return nil, invalidf("type %s to confirm the factory reset", FactoryResetWord)
	}
	if err := h.requirePassword(ctx, a.Current); err != nil {
		return nil, err
	}
	p := h.paths.P(FactoryMarker)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	_, err = f.WriteString("factory reset requested " + h.now().UTC().Format(time.RFC3339) + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = sysconf.SyncDir(filepath.Dir(p))
	}
	if err != nil {
		_ = os.Remove(p)
		return nil, err
	}
	h.log.Warn("factory reset requested; /data is formatted at the next boot")
	return later(ctx, func(ctx context.Context) {
		if _, err := h.os.Run(ctx, nil, "/sbin/reboot"); err != nil {
			h.log.Error("reboot", "err", err)
		}
	}), nil
}

func decodeArgs(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return invalidf("bad arguments: %v", err)
	}
	if dec.More() {
		return invalidf("bad arguments: trailing data")
	}
	return nil
}
