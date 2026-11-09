// Package alsa captures PCM audio from an ALSA capture device with the
// kernel's ioctl interface, without alsa-lib and without cgo. It supports
// what blikvmd needs: interleaved signed 16-bit capture at a fixed rate and
// channel count, hardware timestamps for the capture time of each chunk,
// overrun recovery, and turning on a capture switch control.
package alsa

import (
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Hardware parameter indices from <sound/asound.h>.
const (
	paramAccess     = 0
	paramFormat     = 1
	paramSubformat  = 2
	paramSampleBits = 8
	paramFrameBits  = 9
	paramChannels   = 10
	paramRate       = 11
	paramPeriodTime = 12
	paramPeriodSize = 13
	paramPeriods    = 15
	paramBufferSize = 17
	firstInterval   = paramSampleBits

	accessRWInterleaved = 3
	formatS16LE         = 2
	subformatStd        = 0

	tstampEnable        = 1
	tstampTypeMonotonic = 1

	stateXrun         = 4
	stateSuspended    = 7
	stateDisconnected = 8
)

// Interval flag bits (struct snd_interval bitfield, little endian order).
const (
	ivOpenMin = 1 << 0
	ivOpenMax = 1 << 1
	ivInteger = 1 << 2
	ivEmpty   = 1 << 3
)

type mask [8]uint32

type interval struct {
	Min, Max uint32
	Flags    uint32
}

type hwParams struct {
	Flags     uint32
	Masks     [3]mask
	Mres      [5]mask
	Intervals [12]interval
	Ires      [9]interval
	Rmask     uint32
	Cmask     uint32
	Info      uint32
	Msbits    uint32
	RateNum   uint32
	RateDen   uint32
	FifoSize  uint64
	Sync      [16]byte
	Reserved  [48]byte
}

type swParams struct {
	TstampMode       int32
	PeriodStep       uint32
	SleepMin         uint32
	_                uint32
	AvailMin         uint64
	XferAlign        uint64
	StartThreshold   uint64
	StopThreshold    uint64
	SilenceThreshold uint64
	SilenceSize      uint64
	Boundary         uint64
	Proto            uint32
	TstampType       uint32
	Reserved         [56]byte
}

type timespec struct{ Sec, Nsec int64 }

type status struct {
	State           int32
	_               int32
	TriggerTstamp   timespec
	Tstamp          timespec
	ApplPtr         uint64
	HwPtr           uint64
	Delay           int64
	Avail           uint64
	AvailMax        uint64
	Overrange       uint64
	SuspendedState  int32
	AudioTstampData uint32
	AudioTstamp     timespec
	DriverTstamp    timespec
	AudioTstampAcc  uint32
	Reserved        [20]byte
}

type xferi struct {
	Result int64
	Buf    unsafe.Pointer
	Frames uint64
}

const (
	iocWrite = 1
	iocRead  = 2
)

func ioc(dir, typ, nr, size uintptr) uintptr { return dir<<30 | size<<16 | typ<<8 | nr }

//nolint:gochecknoglobals // ioctl request numbers built by ioc from the struct sizes; TestLayout pins them
var (
	pcmPVersion  = ioc(iocRead, 'A', 0x00, 4)
	pcmHWRefine  = ioc(iocRead|iocWrite, 'A', 0x10, unsafe.Sizeof(hwParams{}))
	pcmHWParams  = ioc(iocRead|iocWrite, 'A', 0x11, unsafe.Sizeof(hwParams{}))
	pcmHWFree    = ioc(0, 'A', 0x12, 0)
	pcmSWParams  = ioc(iocRead|iocWrite, 'A', 0x13, unsafe.Sizeof(swParams{}))
	pcmStatus    = ioc(iocRead, 'A', 0x20, unsafe.Sizeof(status{}))
	pcmPrepare   = ioc(0, 'A', 0x40, 0)
	pcmStart     = ioc(0, 'A', 0x42, 0)
	pcmDrop      = ioc(0, 'A', 0x43, 0)
	pcmReadIFrms = ioc(iocRead, 'A', 0x51, unsafe.Sizeof(xferi{}))
)

// device is the file descriptor layer; tests replace it with a fake.
type device interface {
	ioctl(req uintptr, arg unsafe.Pointer) error
	// wait blocks until the device is readable or the timeout passes.
	wait(timeout time.Duration) error
	close() error
}

type fdDevice int

func (d fdDevice) ioctl(req uintptr, arg unsafe.Pointer) error {
	for {
		_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(d), req, uintptr(arg))
		if e == unix.EINTR {
			continue
		}
		if e != 0 {
			return e
		}
		return nil
	}
}

func (d fdDevice) wait(timeout time.Duration) error {
	fds := []unix.PollFd{{Fd: int32(d), Events: unix.POLLIN}} //nolint:gosec // file descriptors fit in int32
	_, err := unix.Poll(fds, int(timeout/time.Millisecond))
	if errors.Is(err, unix.EINTR) {
		return nil
	}
	if err == nil && fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 && fds[0].Revents&unix.POLLIN == 0 {
		// The PCM reports an xrun or a disconnect as POLLERR; the next
		// read returns the reason.
		return nil
	}
	return err
}

func (d fdDevice) close() error { return unix.Close(int(d)) }

// Config is the capture format. Zero fields get defaults: 2 channels,
// 48000 Hz, 240 frame periods (5 ms) and a 4800 frame buffer (100 ms).
type Config struct {
	Channels     int
	Rate         int
	PeriodFrames int
	BufferFrames int
}

func (c *Config) defaults() {
	if c.Channels <= 0 {
		c.Channels = 2
	}
	if c.Rate <= 0 {
		c.Rate = 48000
	}
	if c.PeriodFrames <= 0 {
		c.PeriodFrames = c.Rate / 200
	}
	if c.BufferFrames < 2*c.PeriodFrames {
		c.BufferFrames = max(2*c.PeriodFrames, c.Rate/10)
	}
}

// Errors from Read.
var (
	// ErrOverrun means frames were lost; the capture has restarted and the
	// next Read continues after a gap.
	ErrOverrun = errors.New("alsa: capture overrun")
	// ErrClosed means Close was called.
	ErrClosed = errors.New("alsa: capture closed")
	// ErrDisconnected means the device went away.
	ErrDisconnected = errors.New("alsa: device disconnected")
	// ErrStalled means no frames arrived for StallTimeout without an
	// error from the device.
	ErrStalled = errors.New("alsa: capture stalled")
)

// StallTimeout is how long Read waits for frames before it returns
// ErrStalled.
const StallTimeout = time.Second

// Capture is an open capture stream.
type Capture struct {
	dev      device
	cfg      Config
	period   int
	buffer   int
	boundary uint64
	closed   atomic.Bool
	started  bool
	// now returns the wall clock and CLOCK_MONOTONIC at the same moment.
	now func() (time.Time, time.Duration)
	// stallAfter is StallTimeout; tests shorten it.
	stallAfter time.Duration
}

// OpenCapture opens the PCM capture node at path (for example
// /dev/snd/pcmC1D0c) and configures it.
func OpenCapture(path string, cfg Config) (*Capture, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	c, err := open(fdDevice(fd), cfg)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func clockNow() (time.Time, time.Duration) {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return time.Now(), time.Duration(ts.Nano())
}

func open(dev device, cfg Config) (*Capture, error) {
	cfg.defaults()
	c := &Capture{dev: dev, cfg: cfg, now: clockNow, stallAfter: StallTimeout}
	if err := c.setup(); err != nil {
		_ = dev.close()
		return nil, err
	}
	return c, nil
}

func anyParams() *hwParams {
	p := &hwParams{Rmask: ^uint32(0)}
	for i := range p.Masks {
		for j := range p.Masks[i] {
			p.Masks[i][j] = ^uint32(0)
		}
	}
	for i := range p.Intervals {
		p.Intervals[i] = interval{Min: 0, Max: ^uint32(0)}
	}
	return p
}

func (p *hwParams) setMask(param, bit int) {
	p.Masks[param] = mask{}
	p.Masks[param][bit/32] = 1 << (bit % 32)
}

func (p *hwParams) iv(param int) *interval { return &p.Intervals[param-firstInterval] }

func (p *hwParams) setInt(param int, v uint32) {
	*p.iv(param) = interval{Min: v, Max: v, Flags: ivInteger}
}

func (c *Capture) refine(p *hwParams) error {
	p.Rmask = ^uint32(0)
	return c.dev.ioctl(pcmHWRefine, unsafe.Pointer(p))
}

// setup negotiates the hardware parameters the way alsa-lib does: fix
// access, format, channels and rate, then take the period and buffer
// sizes nearest to the configured ones that the device allows.
func (c *Capture) setup() error {
	var ver uint32
	if err := c.dev.ioctl(pcmPVersion, unsafe.Pointer(&ver)); err != nil {
		return fmt.Errorf("protocol version: %w", err)
	}
	channels, err := u32("channels", c.cfg.Channels)
	if err != nil {
		return err
	}
	rate, err := u32("rate", c.cfg.Rate)
	if err != nil {
		return err
	}
	wantPeriod, err := u32("period", c.cfg.PeriodFrames)
	if err != nil {
		return err
	}
	wantBuffer, err := u32("buffer", c.cfg.BufferFrames)
	if err != nil {
		return err
	}
	p := anyParams()
	p.setMask(paramAccess, accessRWInterleaved)
	p.setMask(paramFormat, formatS16LE)
	p.setMask(paramSubformat, subformatStd)
	p.setInt(paramChannels, channels)
	p.setInt(paramRate, rate)
	if err := c.refine(p); err != nil {
		return fmt.Errorf("%d channel S16_LE %d Hz capture not supported: %w", c.cfg.Channels, c.cfg.Rate, err)
	}
	if err := c.nearest(p, paramPeriodSize, wantPeriod); err != nil {
		return fmt.Errorf("period size: %w", err)
	}
	if err := c.nearest(p, paramBufferSize, wantBuffer); err != nil {
		return fmt.Errorf("buffer size: %w", err)
	}
	p.Rmask = ^uint32(0)
	if err := c.dev.ioctl(pcmHWParams, unsafe.Pointer(p)); err != nil {
		return fmt.Errorf("hw params: %w", err)
	}
	period, buffer := p.iv(paramPeriodSize).Min, p.iv(paramBufferSize).Min
	c.period, c.buffer = int(period), int(buffer)
	if period == 0 || buffer < period {
		return fmt.Errorf("device chose period %d and buffer %d frames", c.period, c.buffer)
	}
	c.boundary = uint64(buffer)
	for c.boundary*2 <= uint64(1<<63-1)-uint64(buffer) {
		c.boundary *= 2
	}
	sw := swParams{
		TstampMode:     tstampEnable,
		PeriodStep:     1,
		AvailMin:       uint64(period),
		StartThreshold: 1,
		StopThreshold:  uint64(buffer),
		Boundary:       c.boundary,
		Proto:          ver,
		TstampType:     tstampTypeMonotonic,
	}
	if err := c.dev.ioctl(pcmSWParams, unsafe.Pointer(&sw)); err != nil {
		return fmt.Errorf("sw params: %w", err)
	}
	if err := c.dev.ioctl(pcmPrepare, nil); err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	return nil
}

func u32(name string, v int) (uint32, error) {
	if v < 0 || int64(v) > math.MaxUint32 {
		return 0, fmt.Errorf("%s %d out of range", name, v)
	}
	return uint32(v), nil
}

// nearest narrows param to the allowed value closest to want: first the
// exact value, then the nearest end of the allowed range.
func (c *Capture) nearest(p *hwParams, param int, want uint32) error {
	q := *p
	q.setInt(param, want)
	if c.refine(&q) == nil {
		*p = q
		return nil
	}
	iv := *p.iv(param)
	v := min(max(want, iv.Min), iv.Max)
	for _, try := range []uint32{v, iv.Min, iv.Max} {
		q = *p
		q.setInt(param, try)
		if c.refine(&q) == nil {
			*p = q
			return nil
		}
	}
	return fmt.Errorf("no value near %d in [%d, %d]", want, iv.Min, iv.Max)
}

// Params returns the negotiated period and buffer sizes in frames.
func (c *Capture) Params() (period, buffer int) { return c.period, c.buffer }

// Config returns the capture format.
func (c *Capture) Config() Config { return c.cfg }

// Read fills buf with interleaved samples and returns the number of frames
// read and the capture time of the first one. It blocks until at least one
// period is there. After an overrun it restarts the stream and returns
// ErrOverrun with no frames; the next Read follows a gap.
func (c *Capture) Read(buf []int16) (int, time.Time, error) {
	ch := c.cfg.Channels
	frames := len(buf) / ch
	if frames == 0 {
		return 0, time.Time{}, errors.New("alsa: buffer smaller than one frame")
	}
	if !c.started {
		if err := c.dev.ioctl(pcmStart, nil); err != nil {
			return 0, time.Time{}, c.fault("start", err)
		}
		c.started = true
	}
	var waitStart time.Time
	for {
		if c.closed.Load() {
			return 0, time.Time{}, ErrClosed
		}
		x := xferi{Buf: unsafe.Pointer(&buf[0]), Frames: uint64(frames)} //nolint:gosec // frames is len(buf)/ch, so not negative
		err := c.dev.ioctl(pcmReadIFrms, unsafe.Pointer(&x))
		if errors.Is(err, unix.EAGAIN) {
			if waitStart.IsZero() {
				waitStart = time.Now()
			} else if time.Since(waitStart) >= c.stallAfter {
				return 0, time.Time{}, ErrStalled
			}
			if err := c.dev.wait(200 * time.Millisecond); err != nil {
				return 0, time.Time{}, err
			}
			continue
		}
		if err != nil {
			return 0, time.Time{}, c.fault("read", err)
		}
		n := int(x.Result)
		var st status
		if err := c.dev.ioctl(pcmStatus, unsafe.Pointer(&st)); err != nil {
			return 0, time.Time{}, c.fault("status", err)
		}
		left := (st.HwPtr + c.boundary - st.ApplPtr) % c.boundary
		at := c.wall(st.Tstamp).Add(-time.Duration(float64(left+uint64(n)) / float64(c.cfg.Rate) * float64(time.Second))) //nolint:gosec // a successful READI_FRAMES reports the frames read, never negative
		return n, at, nil
	}
}

// wall converts a CLOCK_MONOTONIC timestamp to a time.Time. The result
// keeps the monotonic reading of now, so a later wall clock step does not
// move it against other capture times.
func (c *Capture) wall(ts timespec) time.Time {
	now, mono := c.now()
	t := time.Duration(ts.Sec)*time.Second + time.Duration(ts.Nsec)
	if t == 0 {
		t = mono
	}
	return now.Add(-(mono - t))
}

// fault handles a failed ioctl: it restarts the stream after an overrun or
// a suspend and reports a disconnect.
func (c *Capture) fault(op string, err error) error {
	if c.closed.Load() {
		return ErrClosed
	}
	switch {
	case errors.Is(err, unix.EPIPE), errors.Is(err, unix.ESTRPIPE):
		if e := c.restart(); e != nil {
			return e
		}
		return ErrOverrun
	case errors.Is(err, unix.ENODEV), errors.Is(err, unix.EBADFD):
		var st status
		if c.dev.ioctl(pcmStatus, unsafe.Pointer(&st)) != nil || st.State == stateDisconnected || errors.Is(err, unix.ENODEV) {
			return ErrDisconnected
		}
		if st.State == stateXrun || st.State == stateSuspended {
			if e := c.restart(); e != nil {
				return e
			}
			return ErrOverrun
		}
	}
	return fmt.Errorf("alsa %s: %w", op, err)
}

func (c *Capture) restart() error {
	if err := c.dev.ioctl(pcmPrepare, nil); err != nil {
		if errors.Is(err, unix.ENODEV) {
			return ErrDisconnected
		}
		return fmt.Errorf("alsa prepare: %w", err)
	}
	if err := c.dev.ioctl(pcmStart, nil); err != nil {
		return fmt.Errorf("alsa start: %w", err)
	}
	return nil
}

// Stop makes a Read in another goroutine return ErrClosed within 200 ms.
// It may be called at any time and more than once.
func (c *Capture) Stop() {
	if !c.closed.Swap(true) {
		_ = c.dev.ioctl(pcmDrop, nil)
	}
}

// Close stops the stream and releases the device. Call it from the
// goroutine that reads, or after its last Read returned.
func (c *Capture) Close() error {
	c.Stop()
	_ = c.dev.ioctl(pcmHWFree, nil)
	return c.dev.close()
}
