package helper

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
)

// Confirm window limits for a network change, in seconds.
const (
	MinConfirm     = 30
	MaxConfirm     = 300
	DefaultConfirm = 60
)

func (h *Helper) loadPending() (*Pending, error) {
	b, err := os.ReadFile(h.paths.P(PendingFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p Pending
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	if err := p.Previous.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

func (h *Helper) savePending(p *Pending) error {
	if p == nil {
		err := os.Remove(h.paths.P(PendingFile))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return sysconf.SyncDir(h.paths.P(SystemDir))
	}
	return h.writeFile(h.paths.P(PendingFile), sysconf.Marshal(p), 0o600, -1, -1)
}

// renderNetwork writes the runtime network files for n.
func (h *Helper) renderNetwork(n sysconf.Network) error {
	if err := h.writeRun(RunInterfaces, sysconf.Interfaces(n), 0o644); err != nil {
		return err
	}
	if err := h.writeRun(RunUdhcpc, sysconf.UdhcpcConf(n), 0o644); err != nil {
		return err
	}
	if err := h.writeRun(RunNTPD, sysconf.NTPDConf(n), 0o644); err != nil {
		return err
	}
	if sysconf.OwnDNS(n) {
		if err := h.writeRun(RunResolv, sysconf.ResolvConf(n), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (h *Helper) setHostname(n sysconf.Network) error {
	name := n.Hostname
	if name == "" {
		name = "blikvm"
	}
	return h.os.Sethostname(name)
}

// applyNetwork switches the running system from old to n.
func (h *Helper) applyNetwork(ctx context.Context, old, n sysconf.Network) error {
	bounce := old.Mode != n.Mode || old.Address != n.Address || old.Prefix != n.Prefix ||
		old.Gateway != n.Gateway || old.Hostname != n.Hostname || sysconf.OwnDNS(old) != sysconf.OwnDNS(n)
	var errs []error
	if bounce {
		if _, err := h.os.Run(ctx, nil, "/sbin/ifdown", "-i", h.paths.P(RunInterfaces), "-f", "eth0"); err != nil {
			h.log.Warn("ifdown eth0", "err", err)
		}
		if _, err := h.os.Run(ctx, nil, "/sbin/ip", "-4", "addr", "flush", "dev", "eth0"); err != nil {
			h.log.Warn("flush eth0", "err", err)
		}
	}
	if err := h.setHostname(n); err != nil {
		errs = append(errs, err)
	}
	if err := h.renderNetwork(n); err != nil {
		return err
	}
	if bounce {
		if _, err := h.os.Run(ctx, nil, "/sbin/ifup", "-i", h.paths.P(RunInterfaces), "eth0"); err != nil {
			errs = append(errs, err)
		}
	}
	if !reflect.DeepEqual(old.NTP, n.NTP) {
		if _, err := h.os.Run(ctx, nil, "/sbin/rc-service", "--ifstarted", "ntpd", "restart"); err != nil {
			h.log.Warn("ntpd restart", "err", err)
		}
	}
	return errors.Join(errs...)
}

func (h *Helper) setNetwork(ctx context.Context, a SetNetworkArgs) (*Pending, error) {
	if err := a.Network.Validate(); err != nil {
		return nil, invalid(err)
	}
	if a.Timeout == 0 {
		a.Timeout = DefaultConfirm
	}
	if a.Timeout < MinConfirm || a.Timeout > MaxConfirm {
		return nil, invalidf("the confirm window must be between %d and %d seconds", MinConfirm, MaxConfirm)
	}
	if h.pending != nil {
		return nil, busyf("a network change is waiting for confirmation; keep or revert it first")
	}
	s, err := h.settings()
	if err != nil {
		return nil, err
	}
	now := h.now()
	p := &Pending{Previous: s.Network, Next: a.Network, Applied: now, Deadline: now.Add(time.Duration(a.Timeout) * time.Second)}
	if err := h.savePending(p); err != nil {
		return nil, err
	}
	s.Network = a.Network
	if err := h.saveSettings(s); err != nil {
		_ = h.savePending(nil)
		return nil, err
	}
	h.pending = p
	h.armRevert(p)
	h.log.Info("network change applied, waiting for confirmation", "deadline", p.Deadline.Format(time.RFC3339), "mode", a.Network.Mode, "address", a.Network.Address)
	if err := h.applyNetwork(ctx, p.Previous, p.Next); err != nil {
		h.log.Warn("network change applied with errors; it reverts unless confirmed", "err", err)
	}
	return p, nil
}

func (h *Helper) armRevert(p *Pending) {
	if h.revertTimer != nil {
		h.revertTimer.Stop()
	}
	d := max(0, p.Deadline.Sub(h.now()))
	h.revertTimer = h.afterFunc(d, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.pending != p {
			return
		}
		h.log.Warn("network change was not confirmed in time; reverting")
		if err := h.revertNetwork(context.Background()); err != nil {
			h.log.Error("network revert failed", "err", err)
		}
	})
}

func (h *Helper) confirmNetwork() error {
	if h.pending == nil {
		return notFoundf("no network change is waiting for confirmation")
	}
	if h.revertTimer != nil {
		h.revertTimer.Stop()
	}
	if err := h.savePending(nil); err != nil {
		return err
	}
	h.pending = nil
	h.log.Info("network change confirmed")
	return nil
}

func (h *Helper) revertNetwork(ctx context.Context) error {
	p := h.pending
	if p == nil {
		return notFoundf("no network change is waiting for confirmation")
	}
	if h.revertTimer != nil {
		h.revertTimer.Stop()
	}
	s, err := h.settings()
	if err != nil {
		s = sysconf.Default()
	}
	s.Network = p.Previous
	if err := h.saveSettings(s); err != nil {
		return err
	}
	if err := h.savePending(nil); err != nil {
		return err
	}
	h.pending = nil
	h.log.Info("network settings reverted")
	return h.applyNetwork(ctx, p.Next, p.Previous)
}

// resumePending re-arms the revert timer for a change that was pending when
// the helper restarted.
func (h *Helper) resumePending() {
	p, err := h.loadPending()
	if err != nil {
		h.log.Error("unreadable pending network change; removing it", "err", err)
		_ = h.savePending(nil)
		return
	}
	if p == nil {
		return
	}
	h.pending = p
	h.armRevert(p)
}
