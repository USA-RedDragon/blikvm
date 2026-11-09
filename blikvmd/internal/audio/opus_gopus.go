//go:build !cgo

package audio

import (
	"fmt"

	"github.com/thesyncim/gopus"
)

// OpusLibrary names the Opus encoder this build uses.
const OpusLibrary = "gopus (pure Go, for development builds)"

// opusEncoder adapts gopus, the pure Go encoder that builds without cgo
// use. It takes about twice the CPU time of libopus on the H616, so
// release builds use libopus. Settings are those of the libopus build.
type opusEncoder struct{ e *gopus.Encoder }

// NewOpus returns an Opus encoder for the options: the restricted
// low-delay application (CELT only, 2.5 ms look-ahead) with VBR.
func NewOpus(o Options) (Encoder, error) {
	o.defaults()
	e, err := gopus.NewEncoder(gopus.EncoderConfig{SampleRate: o.Rate, Channels: o.Channels, Application: gopus.ApplicationLowDelay})
	if err != nil {
		return nil, err
	}
	if err := e.SetFrameSize(o.FrameSamples()); err != nil {
		return nil, fmt.Errorf("opus frame %v: %w", o.Frame, err)
	}
	if err := e.SetComplexity(o.Complexity); err != nil {
		return nil, err
	}
	e.SetVBR(true)
	if err := e.SetBitrate(o.Bitrate); err != nil {
		return nil, err
	}
	return &opusEncoder{e: e}, nil
}

// Encode codes one frame. A panic inside the codec becomes an error, so a
// codec bug costs one packet instead of the daemon.
func (o *opusEncoder) Encode(pcm []int16, out []byte) (n int, err error) {
	defer func() {
		if r := recover(); r != nil {
			n, err = 0, fmt.Errorf("opus encoder panic: %v", r)
			o.e.Reset()
		}
	}()
	return o.e.EncodeInt16(pcm, out)
}

func (o *opusEncoder) SetBitrate(bps int) error { return o.e.SetBitrate(bps) }
