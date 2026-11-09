package helper

import (
	"context"
	"errors"
	"os"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
)

// Boot applies the saved settings early at boot, before networking and
// sshd start: shadow file, sudo rule, host name, the runtime files that
// the networking, udhcpc, ntpd, sshd and Wi-Fi services read, and the
// regulatory region. A network change that was not confirmed before the
// reboot is reverted. Boot never stops at the first error; it applies
// what it can and returns all errors.
func (h *Helper) Boot(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	var errs []error
	note := func(what string, err error) {
		if err != nil {
			h.log.Error(what, "err", err)
			errs = append(errs, err)
		}
	}
	if err := os.MkdirAll(h.paths.P(SystemDir), 0o755); err != nil {
		note("creating "+SystemDir, err)
	}
	note("converting the JSON settings files", h.migrateJSON())
	if h.paths.Root == "" && h.SettingsGID >= 0 {
		if err := os.Chown(h.paths.P(SettingsFile), 0, h.SettingsGID); err != nil && !errors.Is(err, os.ErrNotExist) {
			note("settings owner", err)
		}
	}
	note("shadow", h.EnsureShadow())
	note("sudo rule", h.writeSudoers())

	s, err := h.settings()
	if err != nil {
		note("settings are unreadable, using the defaults", err)
		s = sysconf.Default()
	}
	p, err := h.loadPending()
	if !errors.Is(err, os.ErrNotExist) {
		note("pending network change", err)
		if p != nil {
			h.log.Warn("a network change was not confirmed before the reboot; reverting it")
			s.Network = p.Previous
			note("saving reverted settings", h.saveSettings(s))
		}
		note("removing the pending change", h.savePending(nil))
	}

	note("host name", h.setHostname(s.Network))
	note("network files", h.renderNetwork(s.Network))
	note("sshd settings", h.writeRun(RunSSHD, sysconf.SSHDConf(s.SSH), 0o644))
	if _, err := h.renderWiFi(s); err != nil {
		note("wifi config", err)
	}
	if err := h.applyRegion(ctx, s.Region); err != nil {
		h.log.Warn("could not set the regulatory region now; wpa_supplicant sets it when Wi-Fi starts", "region", s.Region, "err", err)
	}
	return errors.Join(errs...)
}
