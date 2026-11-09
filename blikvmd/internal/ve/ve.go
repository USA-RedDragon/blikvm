// Package ve drives a video engine session that decodes JPEG frames into
// NV12 surfaces and encodes surfaces to H.264. The interface follows the
// sun50i-ve kernel ABI (include/uapi/linux/sun50i-ve.h, version 1): user
// space writes every header and chooses the QP; the engine writes the
// slice data. Device is the kernel client; Soft is a software engine with
// the same behavior for tests and development.
package ve

import (
	"errors"
	"fmt"
	"time"
)

// Limits from the ABI.
const (
	MaxSurfaces  = 4
	MaxUnits     = 4
	MaxUnitBytes = 256
)

// Info describes an engine.
type Info struct {
	Name         string
	CABAC        bool
	MinWidth     int
	MinHeight    int
	MaxWidth     int
	MaxHeight    int
	MaxJPEGBytes int
	MaxPasses    int
	// Lossless engines (Soft) code exact copies of the input. The
	// deblocking filter must be off for their output to stay exact.
	Lossless bool
}

// Config sets up a session.
type Config struct {
	Width, Height int
	CABAC         bool
	Surfaces      int
}

// Layout is the surface layout and stream size of a configured session.
type Layout struct {
	LumaStride   int
	LumaRows     int
	ChromaStride int
	ChromaOffset int
	SurfaceBytes int
	StreamBytes  int
}

// Unit is one NAL unit for Encode: the NAL header byte, then the RBSP
// bits without emulation prevention, MSB first. Bits counts the header
// byte.
type Unit struct {
	Data []byte
	Bits int
}

// EncodeRequest is one encoding pass.
type EncodeRequest struct {
	Surface int
	// Key codes an I frame. Otherwise a P frame against the reference.
	Key bool
	// Wide uses the wider motion search.
	Wide bool
	// ReferencePass makes the picture of that earlier pass the reference
	// before this pass runs. 0 keeps the reference.
	ReferencePass uint32
	QP            int
	CABACInitIDC  int
	// DeblockIDC is disable_deblocking_filter_idc; Alpha and Beta are the
	// slice offsets divided by 2.
	DeblockIDC  int
	Alpha, Beta int
	// Units are the parameter sets (optional) and, last, the slice header.
	Units []Unit
	// Stream receives the output; its capacity must be at least
	// Layout.StreamBytes.
	Stream []byte
}

// EncodeResult is the output of a successful pass.
type EncodeResult struct {
	PassID uint32
	// Stream is the Annex B output: every unit with a start code, the slice
	// with its data. It aliases EncodeRequest.Stream.
	Stream []byte
	HWTime time.Duration
}

// DecodeResult is the output of a decode.
type DecodeResult struct {
	Width, Height int
	HWTime        time.Duration
}

// Engine is one session.
type Engine interface {
	Info() Info
	// Configure frees all buffers and sets the session up again: no
	// reference, no passes.
	Configure(Config) (Layout, error)
	// Decode writes a JPEG frame into a surface. On a size mismatch it
	// returns ErrJPEGSize and the frame size in the result.
	Decode(jpeg []byte, surface int) (DecodeResult, error)
	Encode(*EncodeRequest) (EncodeResult, error)
	Close() error
}

// StatusError is the reason a request failed (enum sun50i_ve_status). The
// zero value is SUN50I_VE_ST_OK and is never returned as an error.
type StatusError uint32

// StatusError values.
const (
	ErrInvalid StatusError = iota + 1
	ErrFault
	ErrNotConfigured
	ErrJPEGBad
	ErrJPEGUnsupported
	ErrJPEGSize
	ErrNoReference
	ErrStreamFull
	ErrNoPass
	ErrEngineError
	ErrTimeout
	ErrUnavailable
)

func (s StatusError) Error() string {
	switch s {
	case 0:
		return "ok"
	case ErrInvalid:
		return "invalid request"
	case ErrFault:
		return "bad pointer"
	case ErrNotConfigured:
		return "not configured"
	case ErrJPEGBad:
		return "bad JPEG"
	case ErrJPEGUnsupported:
		return "unsupported JPEG"
	case ErrJPEGSize:
		return "JPEG size differs from the configured size"
	case ErrNoReference:
		return "no reference picture"
	case ErrStreamFull:
		return "frame does not fit the stream buffer"
	case ErrNoPass:
		return "no such pass"
	case ErrEngineError:
		return "engine error"
	case ErrTimeout:
		return "engine timeout"
	case ErrUnavailable:
		return "engine unavailable"
	}
	return fmt.Sprintf("status %d", uint32(s))
}

// Error is a failed request.
type Error struct {
	Op       string
	Status   StatusError
	Err      error
	HWStatus uint32
}

func (e *Error) Error() string {
	msg := "ve " + e.Op + ": " + e.Status.Error()
	if e.Err != nil {
		msg += " (" + e.Err.Error() + ")"
	}
	if e.HWStatus != 0 {
		msg += fmt.Sprintf(" hw_status 0x%08x", e.HWStatus)
	}
	return msg
}

// Is lets errors.Is match a StatusError.
func (e *Error) Is(target error) bool {
	s, ok := target.(StatusError)
	return ok && s == e.Status
}

func (e *Error) Unwrap() error { return e.Err }

// Operation names for Error.Op.
const (
	opConfigure = "configure"
	opDecode    = "decode"
	opEncode    = "encode"
)

// ErrNotSupported means no engine is available on this system.
var ErrNotSupported = errors.New("ve: video engine not available")

func validUnits(units []Unit, key bool) error {
	if len(units) == 0 || len(units) > MaxUnits {
		return &Error{Op: opEncode, Status: ErrInvalid, Err: errors.New("1 to 4 units")}
	}
	for i, u := range units {
		if u.Bits < 8 || u.Bits > 8*MaxUnitBytes || len(u.Data) < (u.Bits+7)/8 {
			return &Error{Op: opEncode, Status: ErrInvalid, Err: fmt.Errorf("unit %d size", i)}
		}
		typ := int(u.Data[0] & 31)
		last := i == len(units)-1
		switch {
		case last && key && typ != 5 && typ != 1, last && !key && typ != 1:
			return &Error{Op: opEncode, Status: ErrInvalid, Err: fmt.Errorf("slice unit type %d", typ)}
		case !last && (typ < 6 || typ > 9):
			return &Error{Op: opEncode, Status: ErrInvalid, Err: fmt.Errorf("unit %d type %d", i, typ)}
		}
	}
	return nil
}
