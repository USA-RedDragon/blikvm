//go:build cgo && linux

package alsa

/*
#cgo pkg-config: alsa
#include <alsa/asoundlib.h>
#include <alsa/pcm_plugin.h>

int snd_ctl_hw_open(snd_ctl_t **handle, const char *name, int card, int mode);
int snd_pcm_null_open(snd_pcm_t **pcmp, const char *name, snd_pcm_stream_t stream, int mode);
*/
import "C"

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func errno[T C.int | C.long](code T) error {
	if code >= 0 {
		return nil
	}
	if code <= -C.SND_ERROR_BEGIN {
		return errors.New(C.GoString(C.snd_strerror(C.int(code))))
	}
	return unix.Errno(-code)
}

// pollInterval bounds how long Read blocks in the device between checks
// for Stop.
const pollInterval = 200 * time.Millisecond

// Capture is an open capture stream.
type Capture struct {
	pcm            *C.snd_pcm_t
	cfg            Config
	period, buffer int
	started        bool
	closed         atomic.Bool
}

// OpenCapture opens the PCM capture node at path (for example
// /dev/snd/pcmC1D0c) and configures it. It opens the card and device with
// alsa-lib's hw plugin directly, so it needs no ALSA configuration files.
func OpenCapture(path string, cfg Config) (*Capture, error) {
	var card, dev int
	if err := node(path, "pcmC%dD%dc", &card, &dev); err != nil {
		return nil, err
	}
	pcm := new(*C.snd_pcm_t)
	if e := C.snd_pcm_hw_open(pcm, nil, C.int(card), C.int(dev), -1, C.SND_PCM_STREAM_CAPTURE, C.SND_PCM_NONBLOCK, 0, 0); e < 0 {
		return nil, fmt.Errorf("open %s: %w", path, errno(e))
	}
	c, err := setup(*pcm, cfg)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// openNull opens alsa-lib's null capture PCM, which reads silence at once.
// The tests use it.
func openNull(cfg Config) (*Capture, error) {
	pcm := new(*C.snd_pcm_t)
	if e := C.snd_pcm_null_open(pcm, nil, C.SND_PCM_STREAM_CAPTURE, C.SND_PCM_NONBLOCK); e < 0 {
		return nil, errno(e)
	}
	return setup(*pcm, cfg)
}

// setup fixes access, format, channels and rate, takes the period and
// buffer sizes nearest to the configured ones, and turns on monotonic
// hardware timestamps. It closes pcm on an error.
func setup(pcm *C.snd_pcm_t, cfg Config) (*Capture, error) {
	cfg.defaults()
	if err := cfg.check(); err != nil {
		C.snd_pcm_close(pcm)
		return nil, err
	}
	hwp, swp := new(*C.snd_pcm_hw_params_t), new(*C.snd_pcm_sw_params_t)
	C.snd_pcm_hw_params_malloc(hwp)
	C.snd_pcm_sw_params_malloc(swp)
	hw, sw := *hwp, *swp
	defer C.snd_pcm_hw_params_free(hw)
	defer C.snd_pcm_sw_params_free(sw)
	period, buffer := C.snd_pcm_uframes_t(cfg.PeriodFrames), C.snd_pcm_uframes_t(cfg.BufferFrames)
	var dir C.int
	steps := []struct {
		what string
		call func() C.int
	}{
		{"hw params", func() C.int { return C.snd_pcm_hw_params_any(pcm, hw) }},
		{"interleaved access", func() C.int { return C.snd_pcm_hw_params_set_access(pcm, hw, C.SND_PCM_ACCESS_RW_INTERLEAVED) }},
		{"S16_LE format", func() C.int { return C.snd_pcm_hw_params_set_format(pcm, hw, C.SND_PCM_FORMAT_S16_LE) }},
		{fmt.Sprintf("%d channels", cfg.Channels), func() C.int { return C.snd_pcm_hw_params_set_channels(pcm, hw, C.uint(cfg.Channels)) }},
		{fmt.Sprintf("%d Hz", cfg.Rate), func() C.int { return C.snd_pcm_hw_params_set_rate(pcm, hw, C.uint(cfg.Rate), 0) }},
		{"period size", func() C.int { return C.snd_pcm_hw_params_set_period_size_near(pcm, hw, &period, &dir) }},
		{"buffer size", func() C.int { return C.snd_pcm_hw_params_set_buffer_size_near(pcm, hw, &buffer) }},
		{"hw params", func() C.int { return C.snd_pcm_hw_params(pcm, hw) }},
		{"sw params", func() C.int { return C.snd_pcm_sw_params_current(pcm, sw) }},
		{"timestamps", func() C.int { return C.snd_pcm_sw_params_set_tstamp_mode(pcm, sw, C.SND_PCM_TSTAMP_ENABLE) }},
		{"monotonic timestamps", func() C.int { return C.snd_pcm_sw_params_set_tstamp_type(pcm, sw, C.SND_PCM_TSTAMP_TYPE_MONOTONIC) }},
		{"sw params", func() C.int { return C.snd_pcm_sw_params(pcm, sw) }},
		{"params", func() C.int { return C.snd_pcm_get_params(pcm, &buffer, &period) }},
	}
	for _, s := range steps {
		if e := s.call(); e < 0 {
			C.snd_pcm_close(pcm)
			return nil, fmt.Errorf("%s: %w", s.what, errno(e))
		}
	}
	return &Capture{pcm: pcm, cfg: cfg, period: int(period), buffer: int(buffer)}, nil
}

// Params returns the negotiated period and buffer sizes in frames.
func (c *Capture) Params() (period, buffer int) { return c.period, c.buffer }

// Read fills buf with interleaved samples and returns the number of frames
// read and the capture time of the first one. It blocks until at least one
// period is there. After an overrun it restarts the stream and returns
// ErrOverrun with no frames; the next Read follows a gap.
func (c *Capture) Read(buf []int16) (int, time.Time, error) {
	frames := len(buf) / c.cfg.Channels
	if frames == 0 {
		return 0, time.Time{}, errors.New("alsa: buffer smaller than one frame")
	}
	var idle time.Time
	for {
		if c.closed.Load() {
			return 0, time.Time{}, ErrClosed
		}
		if !c.started {
			if e := C.snd_pcm_start(c.pcm); e < 0 {
				return 0, time.Time{}, c.fault(C.long(e))
			}
			c.started = true
		}
		n := C.snd_pcm_readi(c.pcm, unsafe.Pointer(&buf[0]), C.snd_pcm_uframes_t(frames))
		if n == -C.EAGAIN {
			if stalled(&idle, time.Now()) {
				return 0, time.Time{}, ErrStalled
			}
			if n = C.long(C.snd_pcm_wait(c.pcm, C.int(pollInterval/time.Millisecond))); n >= 0 || n == -C.EINTR {
				continue
			}
		}
		if n < 0 {
			return 0, time.Time{}, c.fault(n)
		}
		var avail C.snd_pcm_uframes_t
		var ts C.snd_htimestamp_t
		if e := C.snd_pcm_htimestamp(c.pcm, &avail, &ts); e < 0 {
			return 0, time.Time{}, c.fault(C.long(e))
		}
		var mono unix.Timespec
		_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &mono)
		hw := time.Duration(ts.tv_sec)*time.Second + time.Duration(ts.tv_nsec)
		return int(n), captureTime(time.Now(), time.Duration(mono.Nano()), hw, int(avail)+int(n), c.cfg.Rate), nil
	}
}

// fault handles a failed call: it restarts the stream after an overrun or
// a suspend and reports a disconnect.
func (c *Capture) fault(code C.long) error {
	if c.closed.Load() {
		return ErrClosed
	}
	if code == -C.EBADFD {
		switch C.snd_pcm_state(c.pcm) {
		case C.SND_PCM_STATE_XRUN:
			code = -C.EPIPE
		case C.SND_PCM_STATE_SUSPENDED:
			code = -C.ESTRPIPE
		case C.SND_PCM_STATE_DISCONNECTED:
			code = -C.ENODEV
		}
	}
	switch code {
	case -C.ENODEV:
		return ErrDisconnected
	case -C.EPIPE, -C.ESTRPIPE:
		if e := C.snd_pcm_recover(c.pcm, C.int(code), 1); e < 0 {
			if e == -C.ENODEV {
				return ErrDisconnected
			}
			return fmt.Errorf("alsa recover: %w", errno(e))
		}
		c.started = false
		return ErrOverrun
	}
	return fmt.Errorf("alsa: %w", errno(code))
}

// Stop makes a Read in another goroutine return ErrClosed within 200 ms.
// It may be called at any time and more than once.
func (c *Capture) Stop() { c.closed.Store(true) }

// Close stops the stream and releases the device. Call it from the
// goroutine that reads, or after its last Read returned.
func (c *Capture) Close() error {
	c.Stop()
	if c.pcm == nil {
		return nil
	}
	err := errno(C.snd_pcm_close(c.pcm))
	c.pcm = nil
	return err
}

// EnableCaptureSwitches turns on every capture switch of the card with
// alsa-lib's simple mixer (a UAC feature unit's mute, inverted). ctlPath
// is the card's control node, for example /dev/snd/controlC1. It returns
// the names of the mixer elements it changed.
func EnableCaptureSwitches(ctlPath string) ([]string, error) {
	var card int
	if err := node(ctlPath, "controlC%d", &card); err != nil {
		return nil, err
	}
	ctl, hctl, m := new(*C.snd_ctl_t), new(*C.snd_hctl_t), new(*C.snd_mixer_t)
	if e := C.snd_ctl_hw_open(ctl, nil, C.int(card), 0); e < 0 {
		return nil, fmt.Errorf("open %s: %w", ctlPath, errno(e))
	}
	if e := C.snd_hctl_open_ctl(hctl, *ctl); e < 0 {
		C.snd_ctl_close(*ctl)
		return nil, fmt.Errorf("open %s: %w", ctlPath, errno(e))
	}
	if e := C.snd_mixer_open(m, 0); e < 0 {
		C.snd_hctl_close(*hctl)
		return nil, fmt.Errorf("mixer: %w", errno(e))
	}
	defer C.snd_mixer_close(*m)
	if e := C.snd_mixer_attach_hctl(*m, *hctl); e < 0 {
		C.snd_hctl_close(*hctl)
		return nil, fmt.Errorf("mixer: %w", errno(e))
	}
	if e := C.snd_mixer_selem_register(*m, nil, nil); e < 0 {
		return nil, fmt.Errorf("mixer: %w", errno(e))
	}
	if e := C.snd_mixer_load(*m); e < 0 {
		return nil, fmt.Errorf("mixer: %w", errno(e))
	}
	var changed []string
	var errs []error
	for el := C.snd_mixer_first_elem(*m); el != nil; el = C.snd_mixer_elem_next(el) {
		if C.snd_mixer_selem_has_capture_switch(el) == 0 || !anyOff(el) {
			continue
		}
		name := C.GoString(C.snd_mixer_selem_get_name(el))
		if e := C.snd_mixer_selem_set_capture_switch_all(el, 1); e < 0 {
			errs = append(errs, fmt.Errorf("%s: %w", name, errno(e)))
			continue
		}
		changed = append(changed, name)
	}
	return changed, errors.Join(errs...)
}

func anyOff(el *C.snd_mixer_elem_t) bool {
	for ch := C.snd_mixer_selem_channel_id_t(0); ch <= C.SND_MIXER_SCHN_LAST; ch++ {
		var v C.int
		if C.snd_mixer_selem_has_capture_channel(el, ch) != 0 && C.snd_mixer_selem_get_capture_switch(el, ch, &v) == 0 && v == 0 {
			return true
		}
	}
	return false
}
