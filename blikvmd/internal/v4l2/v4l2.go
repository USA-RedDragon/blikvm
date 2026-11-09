//go:build linux

// Package v4l2 captures MJPEG frames from a V4L2 device using mmap buffers.
package v4l2

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	bufTypeVideoCapture = 1
	memoryMmap          = 1
	frmsizeTypeDiscrete = 1
	frmivalTypeDiscrete = 1

	capVideoCapture = 0x00000001
	capStreaming    = 0x04000000
	capDeviceCaps   = 0x80000000
)

// PixFmtMJPEG is the V4L2 fourcc for Motion-JPEG.
const PixFmtMJPEG = 'M' | 'J'<<8 | 'P'<<16 | 'G'<<24

type capability struct {
	Driver       [16]byte
	Card         [32]byte
	BusInfo      [32]byte
	Version      uint32
	Capabilities uint32
	DeviceCaps   uint32
	Reserved     [3]uint32
}

type fmtdesc struct {
	Index       uint32
	Type        uint32
	Flags       uint32
	Description [32]byte
	PixelFormat uint32
	MbusCode    uint32
	Reserved    [3]uint32
}

type frmsizeenum struct {
	Index       uint32
	PixelFormat uint32
	Type        uint32
	Union       [6]uint32
	Reserved    [2]uint32
}

type frmivalenum struct {
	Index       uint32
	PixelFormat uint32
	Width       uint32
	Height      uint32
	Type        uint32
	Union       [6]uint32
	Reserved    [2]uint32
}

type pixFormat struct {
	Width        uint32
	Height       uint32
	PixelFormat  uint32
	Field        uint32
	BytesPerLine uint32
	SizeImage    uint32
	Colorspace   uint32
	Priv         uint32
	Flags        uint32
	YcbcrEnc     uint32
	Quantization uint32
	XferFunc     uint32
}

type format struct {
	Type uint32
	_    uint32
	Raw  [200]byte
}

type captureParm struct {
	Capability   uint32
	CaptureMode  uint32
	Numerator    uint32
	Denominator  uint32
	ExtendedMode uint32
	ReadBuffers  uint32
	Reserved     [4]uint32
}

type streamParm struct {
	Type uint32
	Raw  [200]byte
}

type requestBuffers struct {
	Count        uint32
	Type         uint32
	Memory       uint32
	Capabilities uint32
	Flags        uint8
	Reserved     [3]uint8
}

type timecode struct {
	Type     uint32
	Flags    uint32
	Frames   uint8
	Seconds  uint8
	Minutes  uint8
	Hours    uint8
	Userbits [4]uint8
}

type buffer struct {
	Index     uint32
	Type      uint32
	BytesUsed uint32
	Flags     uint32
	Field     uint32
	_         uint32
	Sec       int64
	Usec      int64
	Timecode  timecode
	Sequence  uint32
	Memory    uint32
	Offset    uint64
	Length    uint32
	Reserved2 uint32
	RequestFD int32
	_         uint32
}

func ioc(dir, nr, size uintptr) uintptr {
	return dir<<30 | size<<16 | 'V'<<8 | nr
}

const (
	iocW  = 1
	iocR  = 2
	iocRW = 3
)

//nolint:gochecknoglobals // ioctl request numbers built by ioc from the struct sizes; TestIoctlNumbers pins them
var (
	vidiocQuerycap      = ioc(iocR, 0, unsafe.Sizeof(capability{}))
	vidiocEnumFmt       = ioc(iocRW, 2, unsafe.Sizeof(fmtdesc{}))
	vidiocSFmt          = ioc(iocRW, 5, unsafe.Sizeof(format{}))
	vidiocReqbufs       = ioc(iocRW, 8, unsafe.Sizeof(requestBuffers{}))
	vidiocQuerybuf      = ioc(iocRW, 9, unsafe.Sizeof(buffer{}))
	vidiocQbuf          = ioc(iocRW, 15, unsafe.Sizeof(buffer{}))
	vidiocDqbuf         = ioc(iocRW, 17, unsafe.Sizeof(buffer{}))
	vidiocStreamon      = ioc(iocW, 18, 4)
	vidiocStreamoff     = ioc(iocW, 19, 4)
	vidiocSParm         = ioc(iocRW, 22, unsafe.Sizeof(streamParm{}))
	vidiocEnumFramesize = ioc(iocRW, 74, unsafe.Sizeof(frmsizeenum{}))
	vidiocEnumFrameival = ioc(iocRW, 75, unsafe.Sizeof(frmivalenum{}))
)

func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	for {
		_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
		if e == unix.EINTR {
			continue
		}
		if e != 0 {
			return e
		}
		return nil
	}
}

func cstr(b []byte) string {
	if i := strings.IndexByte(string(b), 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

// Mode is one discrete MJPEG frame size with its frame rates.
type Mode struct {
	Width  int   `json:"width"`
	Height int   `json:"height"`
	FPS    []int `json:"fps"`
}

// Info describes a capture device.
type Info struct {
	Path   string `json:"path"`
	Driver string `json:"driver"`
	Card   string `json:"card"`
	Bus    string `json:"bus"`
	Modes  []Mode `json:"modes"`
}

func querycap(fd int) (capability, error) {
	var c capability
	err := ioctl(fd, vidiocQuerycap, unsafe.Pointer(&c))
	return c, err
}

func isCapture(c capability) bool {
	caps := c.Capabilities
	if caps&capDeviceCaps != 0 {
		caps = c.DeviceCaps
	}
	return caps&capVideoCapture != 0 && caps&capStreaming != 0
}

func hasMJPEG(fd int) bool {
	for i := uint32(0); ; i++ {
		d := fmtdesc{Index: i, Type: bufTypeVideoCapture}
		if ioctl(fd, vidiocEnumFmt, unsafe.Pointer(&d)) != nil {
			return false
		}
		if d.PixelFormat == PixFmtMJPEG {
			return true
		}
	}
}

func modes(fd int) []Mode {
	var out []Mode
	for i := uint32(0); ; i++ {
		s := frmsizeenum{Index: i, PixelFormat: PixFmtMJPEG}
		if ioctl(fd, vidiocEnumFramesize, unsafe.Pointer(&s)) != nil || s.Type != frmsizeTypeDiscrete {
			break
		}
		m := Mode{Width: int(s.Union[0]), Height: int(s.Union[1])}
		for j := uint32(0); ; j++ {
			iv := frmivalenum{Index: j, PixelFormat: PixFmtMJPEG, Width: s.Union[0], Height: s.Union[1]}
			if ioctl(fd, vidiocEnumFrameival, unsafe.Pointer(&iv)) != nil || iv.Type != frmivalTypeDiscrete {
				break
			}
			if iv.Union[0] > 0 {
				m.FPS = append(m.FPS, int((iv.Union[1]+iv.Union[0]/2)/iv.Union[0]))
			}
		}
		sort.Sort(sort.Reverse(sort.IntSlice(m.FPS)))
		out = append(out, m)
	}
	return out
}

// Probe opens path and reports its identity and MJPEG modes.
func Probe(path string) (Info, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return Info{}, err
	}
	defer unix.Close(fd)
	c, err := querycap(fd)
	if err != nil {
		return Info{}, fmt.Errorf("%s: VIDIOC_QUERYCAP: %w", path, err)
	}
	if !isCapture(c) {
		return Info{}, fmt.Errorf("%s: not a streaming capture device", path)
	}
	if !hasMJPEG(fd) {
		return Info{}, fmt.Errorf("%s: no MJPEG format", path)
	}
	return Info{Path: path, Driver: cstr(c.Driver[:]), Card: cstr(c.Card[:]), Bus: cstr(c.BusInfo[:]), Modes: modes(fd)}, nil
}

// Find returns the first video device that can stream MJPEG.
func Find() (Info, error) {
	paths, _ := filepath.Glob("/dev/video*")
	sort.Strings(paths)
	var errs []error
	for _, p := range paths {
		info, err := Probe(p)
		if err == nil {
			return info, nil
		}
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		return Info{}, errors.New("no /dev/video* devices")
	}
	return Info{}, errors.Join(errs...)
}

// Device is an open capture stream.
type Device struct {
	stale  atomic.Uint64
	fd     int
	bufs   [][]byte
	Width  int
	Height int
	FPS    int
}

// Open configures path for MJPEG at the given size and rate and starts streaming.
func Open(path string, width, height, fps, nbuf int) (*Device, error) {
	w, err := u32("width", width)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	h, err := u32("height", height)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	rate, err := u32("fps", fps)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	n, err := u32("buffers", nbuf)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	d := &Device{fd: fd}
	if err := d.setup(w, h, rate, n); err != nil {
		d.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return d, nil
}

func u32(name string, v int) (uint32, error) {
	if v < 0 || int64(v) > math.MaxUint32 {
		return 0, fmt.Errorf("%s %d out of range", name, v)
	}
	return uint32(v), nil
}

func (d *Device) setup(width, height, fps, nbuf uint32) error {
	f := format{Type: bufTypeVideoCapture}
	pix := (*pixFormat)(unsafe.Pointer(&f.Raw[0]))
	pix.Width = width
	pix.Height = height
	pix.PixelFormat = PixFmtMJPEG
	pix.Field = 1
	if err := ioctl(d.fd, vidiocSFmt, unsafe.Pointer(&f)); err != nil {
		return fmt.Errorf("VIDIOC_S_FMT: %w", err)
	}
	if pix.PixelFormat != PixFmtMJPEG {
		return errors.New("device refused MJPEG")
	}
	d.Width, d.Height = int(pix.Width), int(pix.Height)

	p := streamParm{Type: bufTypeVideoCapture}
	cp := (*captureParm)(unsafe.Pointer(&p.Raw[0]))
	cp.Numerator = 1
	cp.Denominator = fps
	if err := ioctl(d.fd, vidiocSParm, unsafe.Pointer(&p)); err != nil {
		return fmt.Errorf("VIDIOC_S_PARM: %w", err)
	}
	if cp.Numerator > 0 {
		d.FPS = int((cp.Denominator + cp.Numerator/2) / cp.Numerator)
	}

	rb := requestBuffers{Count: nbuf, Type: bufTypeVideoCapture, Memory: memoryMmap}
	if err := ioctl(d.fd, vidiocReqbufs, unsafe.Pointer(&rb)); err != nil {
		return fmt.Errorf("VIDIOC_REQBUFS: %w", err)
	}
	if rb.Count < 2 {
		return errors.New("device gave fewer than 2 buffers")
	}
	for i := uint32(0); i < rb.Count; i++ {
		b := buffer{Index: i, Type: bufTypeVideoCapture, Memory: memoryMmap}
		if err := ioctl(d.fd, vidiocQuerybuf, unsafe.Pointer(&b)); err != nil {
			return fmt.Errorf("VIDIOC_QUERYBUF: %w", err)
		}
		m, err := unix.Mmap(d.fd, int64(b.Offset&0xffffffff), int(b.Length), unix.PROT_READ, unix.MAP_SHARED)
		if err != nil {
			return fmt.Errorf("mmap: %w", err)
		}
		d.bufs = append(d.bufs, m)
		if err := ioctl(d.fd, vidiocQbuf, unsafe.Pointer(&b)); err != nil {
			return fmt.Errorf("VIDIOC_QBUF: %w", err)
		}
	}
	t := uint32(bufTypeVideoCapture)
	if err := ioctl(d.fd, vidiocStreamon, unsafe.Pointer(&t)); err != nil {
		return fmt.Errorf("VIDIOC_STREAMON: %w", err)
	}
	return nil
}

// ErrTimeout is returned by Read when no frame arrived in time.
var ErrTimeout = errors.New("v4l2: frame timeout")

// Read waits up to timeoutMs for a frame and appends it to dst. It also
// returns the capture time of the frame as wall clock time.
func (d *Device) Read(dst []byte, timeoutMs int) ([]byte, time.Time, error) {
	fds := []unix.PollFd{{Fd: int32(d.fd), Events: unix.POLLIN}} //nolint:gosec // file descriptors fit in int32
	for {
		n, err := unix.Poll(fds, timeoutMs)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return dst, time.Time{}, err
		}
		if n == 0 {
			return dst, time.Time{}, ErrTimeout
		}
		break
	}
	if fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 && fds[0].Revents&unix.POLLIN == 0 {
		return dst, time.Time{}, fmt.Errorf("v4l2: poll revents %#x", fds[0].Revents)
	}
	b := buffer{Type: bufTypeVideoCapture, Memory: memoryMmap}
	if err := ioctl(d.fd, vidiocDqbuf, unsafe.Pointer(&b)); err != nil {
		if errors.Is(err, unix.EAGAIN) {
			return dst, time.Time{}, ErrTimeout
		}
		return dst, time.Time{}, fmt.Errorf("VIDIOC_DQBUF: %w", err)
	}
	// If more frames are already waiting, the one just dequeued is stale:
	// hand it back and take the newest, so a backlog in the driver never
	// adds frames of delay.
	for {
		next := buffer{Type: bufTypeVideoCapture, Memory: memoryMmap}
		if ioctl(d.fd, vidiocDqbuf, unsafe.Pointer(&next)) != nil {
			break
		}
		if err := ioctl(d.fd, vidiocQbuf, unsafe.Pointer(&b)); err != nil {
			return dst, time.Time{}, fmt.Errorf("VIDIOC_QBUF: %w", err)
		}
		d.stale.Add(1)
		b = next
	}
	at := CaptureTime(b.Flags, b.Sec, b.Usec, time.Now(), monotonicNow())
	if int(b.Index) < len(d.bufs) {
		n := int(b.BytesUsed)
		if n > len(d.bufs[b.Index]) {
			n = len(d.bufs[b.Index])
		}
		if b.Flags&0x40 == 0 {
			dst = append(dst, d.bufs[b.Index][:n]...)
		}
	}
	if err := ioctl(d.fd, vidiocQbuf, unsafe.Pointer(&b)); err != nil {
		return dst, at, fmt.Errorf("VIDIOC_QBUF: %w", err)
	}
	return dst, at, nil
}

const (
	bufFlagTimestampMask      = 0x0000e000
	bufFlagTimestampMonotonic = 0x00002000
)

func monotonicNow() time.Duration {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts) != nil {
		return 0
	}
	return time.Duration(ts.Nano())
}

// CaptureTime converts a buffer timestamp to wall clock time. UVC stamps
// buffers with CLOCK_MONOTONIC; other timestamps fall back to now.
func CaptureTime(flags uint32, sec, usec int64, now time.Time, mono time.Duration) time.Time {
	if flags&bufFlagTimestampMask != bufFlagTimestampMonotonic || (sec == 0 && usec == 0) || mono == 0 {
		return now
	}
	age := mono - (time.Duration(sec)*time.Second + time.Duration(usec)*time.Microsecond)
	if age < 0 || age > 10*time.Second {
		return now
	}
	return now.Add(-age)
}

// Stale returns how many frames were skipped because a newer one was
// already waiting.
func (d *Device) Stale() uint64 { return d.stale.Load() }

// Close stops streaming and releases the buffers.
func (d *Device) Close() error {
	t := uint32(bufTypeVideoCapture)
	_ = ioctl(d.fd, vidiocStreamoff, unsafe.Pointer(&t))
	for _, m := range d.bufs {
		_ = unix.Munmap(m)
	}
	d.bufs = nil
	return unix.Close(d.fd)
}

// ByPath resolves the /dev/v4l/by-path link that points at path, if any.
func ByPath(path string) string {
	links, _ := filepath.Glob("/dev/v4l/by-path/*")
	for _, l := range links {
		t, err := filepath.EvalSymlinks(l)
		if err == nil && t == path {
			return l
		}
	}
	return ""
}
