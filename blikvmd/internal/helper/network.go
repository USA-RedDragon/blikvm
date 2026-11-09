package helper

import (
	"context"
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

// loadPending reads the pending network change. The error matches
// os.ErrNotExist when there is none.
func (h *Helper) loadPending() (*Pending, error) {
	b, err := os.ReadFile(h.paths.P(PendingFile))
	if err != nil {
		return nil, err
	}
	return decodePending(b, sysconf.DecodeYAML)
}

func decodePending(b []byte, dec func([]byte, any) error) (*Pending, error) {
	var p Pending
	if err := dec(b, &p); err != nil {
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

// setNetwork saves the change as pending and returns a function that
// applies it. The caller runs it after the answer is sent, because the
// change can cut the connection the request came on.
func (h *Helper) setNetwork(ctx context.Context, a SetNetworkArgs) (*Pending, func(), error) {
	if err := a.Network.Validate(); err != nil {
		return nil, nil, invalid(err)
	}
	if a.Timeout == 0 {
		a.Timeout = DefaultConfirm
	}
	if a.Timeout < MinConfirm || a.Timeout > MaxConfirm {
		return nil, nil, invalidf("the confirm window must be between %d and %d seconds", MinConfirm, MaxConfirm)
	}
	if h.pending != nil {
		return nil, nil, busyf("a network change is waiting for confirmation; keep or revert it first")
	}
	s, err := h.settings()
	if err != nil {
		return nil, nil, err
	}
	now := h.now()
	p := &Pending{Previous: s.Network, Next: a.Network, Applied: now, Deadline: now.Add(time.Duration(a.Timeout) * time.Second)}
	if err := h.savePending(p); err != nil {
		return nil, nil, err
	}
	s.Network = a.Network
	if err := h.saveSettings(s); err != nil {
		_ = h.savePending(nil)
		return nil, nil, err
	}
	h.pending = p
	h.netGen++
	gen := h.netGen
	h.armRevert(ctx, p)
	h.log.Info("network change saved, waiting for confirmation", "deadline", p.Deadline.Format(time.RFC3339), "mode", a.Network.Mode, "address", a.Network.Address)
	apply := later(ctx, func(ctx context.Context) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.pending != p || h.netGen != gen {
			return
		}
		if err := h.applyNetwork(ctx, p.Previous, p.Next); err != nil {
			h.log.Warn("network change applied with errors; it reverts unless confirmed", "err", err)
		}
	})
	return p, apply, nil
}

// armRevert starts the timer that reverts p at its deadline. The revert
// keeps the values of ctx but not its cancellation.
func (h *Helper) armRevert(ctx context.Context, p *Pending) {
	if h.revertTimer != nil {
		h.revertTimer.Stop()
	}
	d := max(0, p.Deadline.Sub(h.now()))
	h.revertTimer = h.afterFunc(d, later(ctx, func(ctx context.Context) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.pending != p {
			return
		}
		h.log.Warn("network change was not confirmed in time; reverting")
		apply, err := h.revertNetwork(ctx)
		if err == nil {
			apply()
		} else {
			h.log.Error("network revert failed", "err", err)
		}
	}))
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

// revertNetwork restores the previous settings and returns a function that
// applies them; h.mu must be held for both.
func (h *Helper) revertNetwork(ctx context.Context) (func(), error) {
	p := h.pending
	if p == nil {
		return nil, notFoundf("no network change is waiting for confirmation")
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
		return nil, err
	}
	if err := h.savePending(nil); err != nil {
		return nil, err
	}
	h.pending = nil
	h.netGen++
	gen := h.netGen
	h.log.Info("network settings reverted")
	return later(ctx, func(ctx context.Context) {
		if h.netGen != gen {
			return
		}
		if err := h.applyNetwork(ctx, p.Next, p.Previous); err != nil {
			h.log.Error("applying the reverted network settings", "err", err)
		}
	}), nil
}

// resumePending re-arms the revert timer for a change that was pending when
// the helper restarted.
func (h *Helper) resumePending(ctx context.Context) {
	p, err := h.loadPending()
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		h.log.Error("unreadable pending network change; removing it", "err", err)
		_ = h.savePending(nil)
		return
	}
	h.pending = p
	h.armRevert(ctx, p)
}
