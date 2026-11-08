package ve

import (
	"errors"
	"fmt"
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
	s := Status(st)
	if s == StatusOK {
		s = StatusInvalid
		if errors.Is(err, unix.EFAULT) {
			s = StatusFault
		}
	}
	return &Error{Op: op, Status: s, Err: err, HWStatus: hw}
}

// Info returns the engine limits.
func (d *Device) Info() Info { return d.info }

// Configure implements Engine.
func (d *Device) Configure(c Config) (Layout, error) {
	in := abiConfig{Width: uint32(c.Width), Height: uint32(c.Height), Flags: configEncode, NumSurfaces: uint32(c.Surfaces)}
	if c.CABAC {
		in.Flags |= configCABAC
	}
	err := d.ioctl(iocConfigure, unsafe.Pointer(&in))
	if err != nil {
		return Layout{}, statusErr("configure", err, in.Status, 0)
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
		return DecodeResult{}, &Error{Op: "decode", Status: StatusInvalid}
	}
	in := abiDecode{JPEG: uint64(uintptr(unsafe.Pointer(&jpeg[0]))), JPEGBytes: uint32(len(jpeg)), Surface: uint32(surface)}
	err := d.ioctl(iocDecode, unsafe.Pointer(&in))
	runtime.KeepAlive(jpeg)
	r := DecodeResult{Width: int(in.Width), Height: int(in.Height), HWTime: time.Duration(in.HWTimeNs)}
	return r, statusErr("decode", err, in.Status, in.HWStatus)
}

// Encode implements Engine.
func (d *Device) Encode(r *EncodeRequest) (EncodeResult, error) {
	if err := validUnits(r.Units, r.Key); err != nil {
		return EncodeResult{}, err
	}
	if cap(r.Stream) < d.layout.StreamBytes || cap(r.Stream) == 0 {
		return EncodeResult{}, &Error{Op: "encode", Status: StatusInvalid, Err: errors.New("stream buffer too small")}
	}
	in := abiEncode{
		Surface: uint32(r.Surface), ReferencePass: r.ReferencePass, QP: uint32(r.QP),
		CABACInitIDC: uint32(r.CABACInitIDC), DeblockIDC: uint32(r.DeblockIDC),
		AlphaOffset: int32(r.Alpha), BetaOffset: int32(r.Beta), NumUnits: uint32(len(r.Units)),
	}
	if r.Key {
		in.Flags |= encKey
	}
	if r.Wide && !r.Key {
		in.Flags |= encWideSearch
	}
	d.headers = d.headers[:0]
	for i, u := range r.Units {
		in.UnitBits[i] = uint32(u.Bits)
		d.headers = append(d.headers, u.Data[:(u.Bits+7)/8]...)
	}
	stream := r.Stream[:cap(r.Stream)]
	in.Headers = uint64(uintptr(unsafe.Pointer(&d.headers[0])))
	in.Stream = uint64(uintptr(unsafe.Pointer(&stream[0])))
	in.StreamCapacity = uint32(len(stream))
	err := d.ioctl(iocEncode, unsafe.Pointer(&in))
	runtime.KeepAlive(d.headers)
	runtime.KeepAlive(stream)
	if err != nil {
		return EncodeResult{}, statusErr("encode", err, in.Status, in.HWStatus)
	}
	if int(in.BytesUsed) > len(stream) {
		return EncodeResult{}, &Error{Op: "encode", Status: StatusEngineError, Err: errors.New("bytes_used beyond the buffer")}
	}
	return EncodeResult{PassID: in.PassID, Stream: stream[:in.BytesUsed], HWTime: time.Duration(in.HWTimeNs)}, nil
}

// WriteSurface copies an NV12 surface image in.
func (d *Device) WriteSurface(surface int, img []byte) error {
	return d.surfaceIO(iocSurfaceWrite, "surface write", surface, img)
}

// ReadSurface copies an NV12 surface image out.
func (d *Device) ReadSurface(surface int, img []byte) error {
	return d.surfaceIO(iocSurfaceRead, "surface read", surface, img)
}

func (d *Device) surfaceIO(req uintptr, op string, surface int, img []byte) error {
	if len(img) == 0 || len(img) != d.layout.SurfaceBytes {
		return &Error{Op: op, Status: StatusInvalid, Err: errors.New("image size differs from surface_bytes")}
	}
	in := abiSurfaceIO{Data: uint64(uintptr(unsafe.Pointer(&img[0]))), Bytes: uint32(len(img)), Surface: uint32(surface)}
	err := d.ioctl(req, unsafe.Pointer(&in))
	runtime.KeepAlive(img)
	return statusErr(op, err, in.Status, 0)
}

// Close ends the session.
func (d *Device) Close() error { return d.f.Close() }
