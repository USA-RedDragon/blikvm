//go:build cgo

package audio

/*
#cgo pkg-config: opus
#cgo LDFLAGS: -lm
#include <opus.h>

static int enc_set_bitrate(OpusEncoder *e, opus_int32 v) { return opus_encoder_ctl(e, OPUS_SET_BITRATE(v)); }
static int enc_set_complexity(OpusEncoder *e, opus_int32 v) { return opus_encoder_ctl(e, OPUS_SET_COMPLEXITY(v)); }
static int enc_set_vbr(OpusEncoder *e, opus_int32 v) { return opus_encoder_ctl(e, OPUS_SET_VBR(v)); }
*/
import "C"

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"time"
	"unsafe"
)

// OpusLibrary names the Opus encoder this build uses.
var OpusLibrary = C.GoString(C.opus_get_version_string()) //nolint:gochecknoglobals // read from libopus at init; a cgo call cannot be a constant

// libopusEncoder wraps a libopus encoder. It is not safe for concurrent
// use; the hub calls it from one goroutine.
type libopusEncoder struct {
	mu       sync.Mutex
	e        *C.OpusEncoder
	channels int
	samples  int
}

func opusErr(op string, code C.int) error {
	return fmt.Errorf("opus %s: %s", op, C.GoString(C.opus_strerror(code)))
}

// NewOpus returns an Opus encoder for the options: the restricted
// low-delay application (CELT only, 2.5 ms look-ahead) with VBR.
func NewOpus(o Options) (Encoder, error) {
	o.defaults()
	if !slices.Contains([]time.Duration{2500 * time.Microsecond, 5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 60 * time.Millisecond}, o.Frame) {
		return nil, fmt.Errorf("opus frame %v not supported", o.Frame)
	}
	var code C.int
	e := C.opus_encoder_create(C.opus_int32(o.Rate), C.int(o.Channels), C.OPUS_APPLICATION_RESTRICTED_LOWDELAY, &code)
	if code != C.OPUS_OK || e == nil {
		return nil, opusErr("create", code)
	}
	enc := &libopusEncoder{e: e, channels: o.Channels, samples: o.FrameSamples()}
	runtime.SetFinalizer(enc, (*libopusEncoder).free)
	if c := C.enc_set_complexity(e, C.opus_int32(o.Complexity)); c != C.OPUS_OK {
		return nil, opusErr("complexity", c)
	}
	if c := C.enc_set_vbr(e, 1); c != C.OPUS_OK {
		return nil, opusErr("vbr", c)
	}
	if err := enc.SetBitrate(o.Bitrate); err != nil {
		return nil, err
	}
	return enc, nil
}

func (o *libopusEncoder) free() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.e != nil {
		C.opus_encoder_destroy(o.e)
		o.e = nil
	}
}

// Encode codes one frame of interleaved samples into out.
func (o *libopusEncoder) Encode(pcm []int16, out []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(pcm) != o.samples*o.channels {
		return 0, fmt.Errorf("opus: %d samples, want %d", len(pcm), o.samples*o.channels)
	}
	if len(out) == 0 {
		return 0, errors.New("opus: empty output buffer")
	}
	n := C.opus_encode(o.e, (*C.opus_int16)(unsafe.Pointer(&pcm[0])), C.int(o.samples),
		(*C.uchar)(unsafe.Pointer(&out[0])), C.opus_int32(len(out)))
	if n < 0 {
		return 0, opusErr("encode", n)
	}
	return int(n), nil
}

// SetBitrate sets the target rate in bit/s.
func (o *libopusEncoder) SetBitrate(bps int) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if c := C.enc_set_bitrate(o.e, C.opus_int32(bps)); c != C.OPUS_OK {
		return opusErr("bitrate", c)
	}
	return nil
}
