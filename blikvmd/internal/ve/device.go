package ve

import (
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// DevicePath is the default device node.
const DevicePath = "/dev/sun50i-ve"

// Device is a session on the kernel driver. Its methods must not be called
// concurrently.
type Device struct {
	f       *os.File
	info    Info
	layout  Layout
	headers []byte
}

// OpenDevice opens a session. It fails with ErrNotSupported on other
// systems than linux/arm64 and when the device node does not exist.
func OpenDevice(path string) (*Device, error) {
	if path == "" {
		path = DevicePath
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "arm64" {
		return nil, fmt.Errorf("%w on %s/%s", ErrNotSupported, runtime.GOOS, runtime.GOARCH)
	}
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s missing", ErrNotSupported, path)
	}
	if err != nil {
		return nil, err
	}
	d := &Device{f: f}
	var in abiInfo
	if err := d.ioctl(iocInfo, unsafe.Pointer(&in)); err != nil {
		f.Close()
		return nil, fmt.Errorf("ve info: %w", err)
	}
	if in.ABIVersion != abiVersion {
		f.Close()
		return nil, fmt.Errorf("ve: kernel ABI version %d, want %d", in.ABIVersion, abiVersion)
	}
	if in.Caps&capJPEGDecode == 0 || in.Caps&capH264Encode == 0 {
		f.Close()
		return nil, fmt.Errorf("%w: caps 0x%x lack JPEG decode or H.264 encode", ErrNotSupported, in.Caps)
	}
	d.info = infoFrom(&in)
	return d, nil
}

func infoFrom(in *abiInfo) Info {
	return Info{
		Name: fmt.Sprintf("sun50i-ve hw 0x%08x", in.HWVersion), CABAC: in.Caps&capH264CABAC != 0,
		MinWidth: int(max(in.MinWidth, in.MinEncWidth)), MinHeight: int(max(in.MinHeight, in.MinEncHeight)),
		MaxWidth: int(in.MaxWidth), MaxHeight: int(in.MaxHeight), MaxJPEGBytes: int(in.MaxJPEGBytes),
		MaxPasses: int(in.MaxPasses),
	}
}

// ioctl runs a request, repeating it on EINTR (which the ABI defines as
// having had no effect).
func (d *Device) ioctl(req uintptr, arg unsafe.Pointer) error {
	conn, err := d.f.SyscallConn()
	if err != nil {
		return err
	}
	var errno syscall.Errno
	cerr := conn.Control(func(fd uintptr) {
		for {
			_, _, errno = unix.Syscall(unix.SYS_IOCTL, fd, req, uintptr(arg))
			if errno != unix.EINTR {
				return
			}
		}
	})
	if cerr != nil {
		return cerr
	}
	if errno != 0 {
		return errno
	}
	return nil
}

func statusErr(op string, err error, st, hw uint32) error {
	if err == nil {
		return nil
	}
	s := StatusError(st)
	if s == 0 {
		s = ErrInvalid
		if errors.Is(err, unix.EFAULT) {
			s = ErrFault
		}
	}
	return &Error{Op: op, Status: s, Err: err, HWStatus: hw}
}

// Info returns the engine limits.
func (d *Device) Info() Info { return d.info }

// Configure implements Engine.
func (d *Device) Configure(c Config) (Layout, error) {
	w, okW := toU32(c.Width)
	h, okH := toU32(c.Height)
	n, okN := toU32(c.Surfaces)
	if !okW || !okH || !okN {
		return Layout{}, &Error{Op: opConfigure, Status: ErrInvalid, Err: errors.New("size or surface count out of range")}
	}
	in := abiConfig{Width: w, Height: h, Flags: configEncode, NumSurfaces: n}
	if c.CABAC {
		in.Flags |= configCABAC
	}
	err := d.ioctl(iocConfigure, unsafe.Pointer(&in))
	if err != nil {
		return Layout{}, statusErr(opConfigure, err, in.Status, 0)
	}
	d.layout = Layout{
		LumaStride: int(in.LumaStride), LumaRows: int(in.LumaRows), ChromaStride: int(in.ChromaStride),
		ChromaOffset: int(in.ChromaOffset), SurfaceBytes: int(in.SurfaceBytes), StreamBytes: int(in.StreamBytes),
	}
	return d.layout, nil
}

// Decode implements Engine.
func (d *Device) Decode(jpeg []byte, surface int) (DecodeResult, error) {
	if len(jpeg) == 0 {
		return DecodeResult{}, &Error{Op: opDecode, Status: ErrInvalid}
	}
	size, okSize := toU32(len(jpeg))
	surf, okSurf := toU32(surface)
	if !okSize || !okSurf {
		return DecodeResult{}, &Error{Op: opDecode, Status: ErrInvalid, Err: errors.New("JPEG size or surface out of range")}
	}
	in := abiDecode{JPEG: uint64(uintptr(unsafe.Pointer(&jpeg[0]))), JPEGBytes: size, Surface: surf}
	err := d.ioctl(iocDecode, unsafe.Pointer(&in))
	runtime.KeepAlive(jpeg)
	r := DecodeResult{Width: int(in.Width), Height: int(in.Height), HWTime: hwTime(in.HWTimeNs)}
	return r, statusErr(opDecode, err, in.Status, in.HWStatus)
}

// Encode implements Engine.
func (d *Device) Encode(r *EncodeRequest) (EncodeResult, error) {
	if err := validUnits(r.Units, r.Key); err != nil {
		return EncodeResult{}, err
	}
	if cap(r.Stream) < d.layout.StreamBytes || cap(r.Stream) == 0 {
		return EncodeResult{}, &Error{Op: opEncode, Status: ErrInvalid, Err: errors.New("stream buffer too small")}
	}
	surface, okSurface := toU32(r.Surface)
	qp, okQP := toU32(r.QP)
	cabac, okCABAC := toU32(r.CABACInitIDC)
	deblock, okDeblock := toU32(r.DeblockIDC)
	alpha, okAlpha := toI32(r.Alpha)
	beta, okBeta := toI32(r.Beta)
	if !okSurface || !okQP || !okCABAC || !okDeblock || !okAlpha || !okBeta {
		return EncodeResult{}, &Error{Op: opEncode, Status: ErrInvalid, Err: errors.New("request field out of range")}
	}
	in := abiEncode{
		Surface: surface, ReferencePass: r.ReferencePass, QP: qp, CABACInitIDC: cabac, DeblockIDC: deblock,
		AlphaOffset: alpha, BetaOffset: beta, NumUnits: uint32(len(r.Units)), //nolint:gosec // validUnits keeps len(r.Units) in [1,MaxUnits]
	}
	if r.Key {
		in.Flags |= encKey
	}
	if r.Wide && !r.Key {
		in.Flags |= encWideSearch
	}
	d.headers = d.headers[:0]
	for i, u := range r.Units {
		in.UnitBits[i] = uint32(u.Bits) //nolint:gosec // validUnits keeps u.Bits in [8,8*MaxUnitBytes]
		d.headers = append(d.headers, u.Data[:(u.Bits+7)/8]...)
	}
	stream := r.Stream[:cap(r.Stream)]
	in.Headers = uint64(uintptr(unsafe.Pointer(&d.headers[0])))
	in.Stream = uint64(uintptr(unsafe.Pointer(&stream[0])))
	in.StreamCapacity = uint32(min(uint64(len(stream)), math.MaxUint32)) //nolint:gosec // clamped to math.MaxUint32
	err := d.ioctl(iocEncode, unsafe.Pointer(&in))
	runtime.KeepAlive(d.headers)
	runtime.KeepAlive(stream)
	if err != nil {
		return EncodeResult{}, statusErr(opEncode, err, in.Status, in.HWStatus)
	}
	if int(in.BytesUsed) > len(stream) {
		return EncodeResult{}, &Error{Op: opEncode, Status: ErrEngineError, Err: errors.New("bytes_used beyond the buffer")}
	}
	return EncodeResult{PassID: in.PassID, Stream: stream[:in.BytesUsed], HWTime: hwTime(in.HWTimeNs)}, nil
}

// Close ends the session.
func (d *Device) Close() error { return d.f.Close() }

// toU32 converts an int to a uint32 field and reports whether it fits.
func toU32(v int) (uint32, bool) {
	if v < 0 || uint64(v) > math.MaxUint32 {
		return 0, false
	}
	return uint32(v), true
}

// toI32 converts an int to an int32 field and reports whether it fits.
func toI32(v int) (int32, bool) {
	if v < math.MinInt32 || v > math.MaxInt32 {
		return 0, false
	}
	return int32(v), true
}

// hwTime converts the engine time in nanoseconds, saturating at the
// largest Duration.
func hwTime(ns uint64) time.Duration {
	if ns > math.MaxInt64 {
		return math.MaxInt64
	}
	return time.Duration(ns)
}
