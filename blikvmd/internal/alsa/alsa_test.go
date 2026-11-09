package alsa

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// TestLayout checks the structs and ioctl numbers against <sound/asound.h>.
// The values were printed by a C program built with gcc against the kernel
// headers, for x86_64 and for aarch64 (run under qemu-aarch64); both gave
// the same numbers.
func TestLayout(t *testing.T) {
	sizes := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"snd_pcm_hw_params", unsafe.Sizeof(hwParams{}), 608},
		{"snd_mask", unsafe.Sizeof(mask{}), 32},
		{"snd_interval", unsafe.Sizeof(interval{}), 12},
		{"snd_pcm_sw_params", unsafe.Sizeof(swParams{}), 136},
		{"snd_pcm_status", unsafe.Sizeof(status{}), 152},
		{"snd_xferi", unsafe.Sizeof(xferi{}), 24},
		{"snd_ctl_elem_list", unsafe.Sizeof(elemList{}), 80},
		{"snd_ctl_elem_id", unsafe.Sizeof(elemID{}), 64},
		{"snd_ctl_elem_info", unsafe.Sizeof(elemInfo{}), 272},
		{"snd_ctl_elem_value", unsafe.Sizeof(elemValue{}), 1224},
		{"hw_params.masks", unsafe.Offsetof(hwParams{}.Masks), 4},
		{"hw_params.intervals", unsafe.Offsetof(hwParams{}.Intervals), 260},
		{"hw_params.rmask", unsafe.Offsetof(hwParams{}.Rmask), 512},
		{"hw_params.cmask", unsafe.Offsetof(hwParams{}.Cmask), 516},
		{"hw_params.info", unsafe.Offsetof(hwParams{}.Info), 520},
		{"hw_params.msbits", unsafe.Offsetof(hwParams{}.Msbits), 524},
		{"hw_params.rate_num", unsafe.Offsetof(hwParams{}.RateNum), 528},
		{"hw_params.fifo_size", unsafe.Offsetof(hwParams{}.FifoSize), 536},
		{"sw_params.period_step", unsafe.Offsetof(swParams{}.PeriodStep), 4},
		{"sw_params.sleep_min", unsafe.Offsetof(swParams{}.SleepMin), 8},
		{"sw_params.avail_min", unsafe.Offsetof(swParams{}.AvailMin), 16},
		{"sw_params.xfer_align", unsafe.Offsetof(swParams{}.XferAlign), 24},
		{"sw_params.start_threshold", unsafe.Offsetof(swParams{}.StartThreshold), 32},
		{"sw_params.stop_threshold", unsafe.Offsetof(swParams{}.StopThreshold), 40},
		{"sw_params.silence_threshold", unsafe.Offsetof(swParams{}.SilenceThreshold), 48},
		{"sw_params.silence_size", unsafe.Offsetof(swParams{}.SilenceSize), 56},
		{"sw_params.boundary", unsafe.Offsetof(swParams{}.Boundary), 64},
		{"sw_params.proto", unsafe.Offsetof(swParams{}.Proto), 72},
		{"sw_params.tstamp_type", unsafe.Offsetof(swParams{}.TstampType), 76},
		{"status.trigger_tstamp", unsafe.Offsetof(status{}.TriggerTstamp), 8},
		{"status.tstamp", unsafe.Offsetof(status{}.Tstamp), 24},
		{"status.appl_ptr", unsafe.Offsetof(status{}.ApplPtr), 40},
		{"status.hw_ptr", unsafe.Offsetof(status{}.HwPtr), 48},
		{"status.delay", unsafe.Offsetof(status{}.Delay), 56},
		{"status.avail", unsafe.Offsetof(status{}.Avail), 64},
		{"status.avail_max", unsafe.Offsetof(status{}.AvailMax), 72},
		{"status.overrange", unsafe.Offsetof(status{}.Overrange), 80},
		{"status.suspended_state", unsafe.Offsetof(status{}.SuspendedState), 88},
		{"status.audio_tstamp_data", unsafe.Offsetof(status{}.AudioTstampData), 92},
		{"status.audio_tstamp", unsafe.Offsetof(status{}.AudioTstamp), 96},
		{"status.driver_tstamp", unsafe.Offsetof(status{}.DriverTstamp), 112},
		{"elem_value.value", unsafe.Offsetof(elemValue{}.Value), 72},
		{"elem_info.value", unsafe.Offsetof(elemInfo{}.Value), 80},
		{"elem_list.pids", unsafe.Offsetof(elemList{}.Pids), 16},
	}
	for _, s := range sizes {
		if s.got != s.want {
			t.Errorf("%s = %d, want %d", s.name, s.got, s.want)
		}
	}
	ioctls := []struct {
		name      string
		got, want uintptr
	}{
		{"HW_REFINE", pcmHWRefine, 0xc2604110},
		{"HW_PARAMS", pcmHWParams, 0xc2604111},
		{"HW_FREE", pcmHWFree, 0x4112},
		{"SW_PARAMS", pcmSWParams, 0xc0884113},
		{"STATUS", pcmStatus, 0x80984120},
		{"PREPARE", pcmPrepare, 0x4140},
		{"START", pcmStart, 0x4142},
		{"DROP", pcmDrop, 0x4143},
		{"READI_FRAMES", pcmReadIFrms, 0x80184151},
		{"PVERSION", pcmPVersion, 0x80044100},
		{"CTL_ELEM_LIST", ctlElemList, 0xc0505510},
		{"CTL_ELEM_INFO", ctlElemInfo, 0xc1105511},
		{"CTL_ELEM_READ", ctlElemRead, 0xc4c85512},
		{"CTL_ELEM_WRITE", ctlElemWrite, 0xc4c85513},
	}
	for _, i := range ioctls {
		if i.got != i.want {
			t.Errorf("%s = %#x, want %#x", i.name, i.got, i.want)
		}
	}
}

// fakePCM behaves like a USB audio capture stream on a virtual clock: the
// hardware pointer moves one period at a time, each frame holds its own
// index in every channel, and too many frames in the buffer stop the
// stream with an xrun.
type fakePCM struct {
	t        *testing.T
	periodLo uint32
	periodHi uint32
	bufferHi uint32
	period   uint32
	buffer   uint32
	sw       swParams
	state    int
	hw, appl uint64
	mono     time.Duration
	hwAt     time.Duration
	calls    []string
	closed   bool
	stall    bool
}

func newFake(t *testing.T) *fakePCM {
	return &fakePCM{t: t, periodLo: 96, periodHi: 2400, bufferHi: 9600, mono: time.Hour}
}

func intersect(iv *interval, lo, hi uint32) bool {
	iv.Min, iv.Max = max(iv.Min, lo), min(iv.Max, hi)
	return iv.Min <= iv.Max
}

func (f *fakePCM) refine(p *hwParams) error {
	if p.Masks[paramAccess][0]&(1<<accessRWInterleaved) == 0 || p.Masks[paramFormat][0]&(1<<formatS16LE) == 0 {
		return unix.EINVAL
	}
	if !intersect(p.iv(paramChannels), 2, 2) || !intersect(p.iv(paramRate), 48000, 48000) {
		return unix.EINVAL
	}
	if !intersect(p.iv(paramPeriodSize), f.periodLo, f.periodHi) {
		return unix.EINVAL
	}
	if !intersect(p.iv(paramBufferSize), 2*p.iv(paramPeriodSize).Min, f.bufferHi) {
		return unix.EINVAL
	}
	return nil
}

func (f *fakePCM) advance() {
	f.mono += time.Duration(f.period) * time.Second / 48000
	f.hwAt = f.mono
	if f.state == 3 {
		f.hw += uint64(f.period)
		if f.hw-f.appl >= uint64(f.buffer) {
			f.state = stateXrun
		}
	}
}

func (f *fakePCM) ioctl(req uintptr, arg unsafe.Pointer) error {
	switch req {
	case pcmPVersion:
		*(*int32)(arg) = 0x00020012
		f.calls = append(f.calls, "pversion")
	case pcmHWRefine:
		f.calls = append(f.calls, "refine")
		return f.refine((*hwParams)(arg))
	case pcmHWParams:
		f.calls = append(f.calls, "hw_params")
		p := (*hwParams)(arg)
		if err := f.refine(p); err != nil {
			return err
		}
		for i := range p.Intervals {
			p.Intervals[i].Max = p.Intervals[i].Min
		}
		f.period, f.buffer = p.iv(paramPeriodSize).Min, p.iv(paramBufferSize).Min
		f.state = 1
	case pcmSWParams:
		f.calls = append(f.calls, "sw_params")
		f.sw = *(*swParams)(arg)
		b := f.sw.Boundary
		if f.sw.AvailMin == 0 || b < uint64(f.buffer) || b%uint64(f.buffer) != 0 || b*2 <= 1<<63-1-uint64(f.buffer) {
			return unix.EINVAL
		}
	case pcmPrepare:
		f.calls = append(f.calls, "prepare")
		f.state, f.hw, f.appl = 2, 0, 0
	case pcmStart:
		f.calls = append(f.calls, "start")
		if f.state != 2 {
			return unix.EBADFD
		}
		f.state = 3
	case pcmDrop:
		f.calls = append(f.calls, "drop")
		f.state = 1
	case pcmHWFree:
		f.calls = append(f.calls, "hw_free")
		f.state = 0
	case pcmReadIFrms:
		x := (*xferi)(arg)
		switch f.state {
		case stateXrun:
			return unix.EPIPE
		case 3:
		default:
			return unix.EBADFD
		}
		avail := f.hw - f.appl
		if avail == 0 {
			return unix.EAGAIN
		}
		n := min(avail, x.Frames)
		buf := unsafe.Slice((*int16)(x.Buf), n*2)
		for i := range n {
			v := int16(f.appl + i)
			buf[2*i], buf[2*i+1] = v, -v
		}
		f.appl += n
		x.Result = int64(n)
	case pcmStatus:
		st := (*status)(arg)
		*st = status{State: int32(f.state), HwPtr: f.hw % f.sw.Boundary, ApplPtr: f.appl % f.sw.Boundary,
			Tstamp: timespec{Sec: int64(f.hwAt / time.Second), Nsec: int64(f.hwAt % time.Second)}}
	default:
		f.t.Fatalf("unexpected ioctl %#x", req)
	}
	return nil
}

func (f *fakePCM) wait(time.Duration) error {
	if !f.stall {
		f.advance()
	}
	return nil
}

func (f *fakePCM) close() error { f.closed = true; return nil }

func epoch() time.Time { return time.Unix(1_800_000_000, 0) }

func openFake(t *testing.T, f *fakePCM, cfg Config) *Capture {
	t.Helper()
	c, err := open(f, cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.now = func() (time.Time, time.Duration) { return epoch().Add(f.mono), f.mono }
	return c
}

func TestNegotiate(t *testing.T) {
	f := newFake(t)
	c := openFake(t, f, Config{PeriodFrames: 48, BufferFrames: 4800})
	if p, b := c.Params(); p != 96 || b != 4800 {
		t.Fatalf("period %d buffer %d, want the nearest allowed period 96 and buffer 4800", p, b)
	}
	if f.sw.TstampMode != tstampEnable || f.sw.TstampType != tstampTypeMonotonic || f.sw.Proto != 0x00020012 || f.sw.AvailMin != 96 || f.sw.StopThreshold != 4800 {
		t.Fatalf("sw params %+v", f.sw)
	}
	if f.state != 2 {
		t.Fatalf("state %d, want prepared", f.state)
	}
	c2 := openFake(t, newFake(t), Config{})
	if p, b := c2.Params(); p != 240 || b != 4800 {
		t.Fatalf("defaults: period %d buffer %d", p, b)
	}
}

func TestRefused(t *testing.T) {
	f := newFake(t)
	if _, err := open(f, Config{Channels: 1}); err == nil {
		t.Fatal("mono capture accepted")
	}
	if !f.closed {
		t.Fatal("device not closed after a failed setup")
	}
}

func TestConfigOutOfRange(t *testing.T) {
	f := newFake(t)
	_, err := open(f, Config{BufferFrames: 1<<32 + 4800})
	if err == nil || !strings.Contains(err.Error(), "buffer 4294972096 out of range") {
		t.Fatalf("err %v, want a range error instead of a buffer of 4800 frames", err)
	}
	if !f.closed {
		t.Fatal("device not closed after a failed setup")
	}
}

func TestReadContinuityAndTime(t *testing.T) {
	f := newFake(t)
	c := openFake(t, f, Config{})
	buf := make([]int16, 2*480)
	next := 0
	for range 50 {
		n, at, err := c.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		for i := range n {
			if buf[2*i] != int16(next) || buf[2*i+1] != -int16(next) {
				t.Fatalf("frame %d holds %d/%d", next, buf[2*i], buf[2*i+1])
			}
			// The fake's frame k is captured at start + k/48000 s; the
			// stream starts at the first wait after START.
			next++
		}
		start := epoch().Add(time.Hour)
		want := start.Add(time.Duration(next-n) * time.Second / 48000)
		if d := at.Sub(want); d < -time.Microsecond || d > time.Microsecond {
			t.Fatalf("chunk at frame %d: capture time off by %v", next-n, d)
		}
	}
}

func TestOverrunRecovers(t *testing.T) {
	f := newFake(t)
	c := openFake(t, f, Config{})
	buf := make([]int16, 2*240)
	if _, _, err := c.Read(buf); err != nil {
		t.Fatal(err)
	}
	for range 25 {
		f.advance()
	}
	if _, _, err := c.Read(buf); !errors.Is(err, ErrOverrun) {
		t.Fatalf("err %v, want overrun", err)
	}
	n, _, err := c.Read(buf)
	if err != nil || n == 0 {
		t.Fatalf("after overrun: %d frames, %v", n, err)
	}
	if buf[0] != 0 {
		t.Fatalf("restarted stream begins at frame %d", buf[0])
	}
}

func TestStop(t *testing.T) {
	f := newFake(t)
	f.stall = true
	c := openFake(t, f, Config{})
	done := make(chan error)
	go func() {
		_, _, err := c.Read(make([]int16, 480))
		done <- err
	}()
	time.Sleep(10 * time.Millisecond)
	c.closed.Store(true)
	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Fatalf("err %v", err)
	}
	if err := c.Close(); err != nil || !f.closed {
		t.Fatalf("close %v", err)
	}
}

// fakeCtl is a control device with two mixer elements.
type fakeCtl struct {
	vals   map[uint32][]int64
	names  map[uint32]string
	writes int
}

func (f *fakeCtl) ioctl(req uintptr, arg unsafe.Pointer) error {
	switch req {
	case ctlElemList:
		l := (*elemList)(arg)
		l.Count = uint32(len(f.names))
		if l.Space > 0 {
			ids := unsafe.Slice((*elemID)(l.Pids), l.Space)
			i := 0
			for n := uint32(1); n <= uint32(len(f.names)); n++ {
				ids[i] = elemID{Numid: n, Iface: ifaceMixer}
				copy(ids[i].Name[:], f.names[n])
				i++
			}
			l.Used = uint32(i)
		}
	case ctlElemInfo:
		in := (*elemInfo)(arg)
		in.Type, in.Access, in.Count = elemTypeBoolean, accessWrite|1, uint32(len(f.vals[in.ID.Numid]))
	case ctlElemRead:
		v := (*elemValue)(arg)
		copy(v.Value[:], f.vals[v.ID.Numid])
	case ctlElemWrite:
		v := (*elemValue)(arg)
		f.writes++
		copy(f.vals[v.ID.Numid], v.Value[:])
	default:
		return unix.EINVAL
	}
	return nil
}

func (f *fakeCtl) wait(time.Duration) error { return nil }
func (f *fakeCtl) close() error             { return nil }

func TestCaptureSwitch(t *testing.T) {
	f := &fakeCtl{names: map[uint32]string{1: "Mic Capture Switch", 2: "Speaker Playback Switch"},
		vals: map[uint32][]int64{1: {0}, 2: {0}}}
	ch, err := enableCaptureSwitches(f)
	if err != nil || len(ch) != 1 || ch[0] != "Mic Capture Switch" || f.vals[1][0] != 1 || f.vals[2][0] != 0 {
		t.Fatalf("changed %v err %v vals %v", ch, err, f.vals)
	}
	if ch, _ := enableCaptureSwitches(f); len(ch) != 0 || f.writes != 1 {
		t.Fatalf("second pass changed %v", ch)
	}
}

func TestFindCard(t *testing.T) {
	root := t.TempDir()
	mk := func(p, s string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, p string) {
		_ = os.MkdirAll(filepath.Join(root, target), 0o755)
		_ = os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755)
		if err := os.Symlink(filepath.Join(root, target), filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}
	mk("proc/asound/card0/id", "Codec\n")
	mk("proc/asound/card1/id", "MS2131\n")
	mk("proc/asound/card1/usbid", "345f:2131\n")
	mk("proc/asound/card2/id", "MS2131_1\n")
	mk("proc/asound/card2/usbid", "345f:2131\n")
	link("sys/devices/usb1/1-1/1-1:1.2", "sys/class/sound/card1/device")
	link("sys/devices/usb2/2-1/2-1:1.2", "sys/class/sound/card2/device")
	link("sys/devices/usb2/2-1/2-1:1.0", "sys/class/video4linux/video0/device")
	c, err := FindCard(root, "345F:2131", "/dev/video0")
	if err != nil || c.Index != 2 || c.Capture() != "/dev/snd/pcmC2D0c" || c.Control() != "/dev/snd/controlC2" {
		t.Fatalf("%+v %v", c, err)
	}
	if c, err := FindCard(root, "345f:2131", ""); err != nil || c.Index != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := FindCard(root, "1234:5678", ""); err == nil {
		t.Fatal("found a missing card")
	}
}

func TestStallReturnsError(t *testing.T) {
	f := newFake(t)
	f.stall = true
	c := openFake(t, f, Config{})
	c.stallAfter = 50 * time.Millisecond
	done := make(chan error, 1)
	go func() {
		_, _, err := c.Read(make([]int16, 480))
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrStalled) {
			t.Fatalf("err %v, want ErrStalled", err)
		}
	case <-time.After(3 * time.Second):
		c.closed.Store(true)
		t.Fatal("Read waits forever on a device that sends nothing")
	}
}
