// Package vetest has a video engine whose frame sizes follow the QP like
// a real encoder, for tests of rate control and transports.
package vetest

import (
	"math"
	"sync"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve"
)

// Model is a ve.Engine that writes the given headers and then filler
// slice data of Complexity * 2^(-QP/6) bits (four times that for key
// frames). The output is a valid Annex B byte stream but not decodable
// video.
type Model struct {
	// Complexity is the size in bits of a P frame at QP 0.
	Complexity float64
	// DecodeTime and EncodeTime are how long Decode and Encode take.
	// While they run they hold Engine, if set: share one Engine between
	// models to model sessions on one video engine, which runs one job at
	// a time.
	DecodeTime, EncodeTime time.Duration
	Engine                 *sync.Mutex
	mu                     sync.Mutex
	pass                   uint32
}

// Info implements ve.Engine.
func (m *Model) Info() ve.Info {
	return ve.Info{Name: "model", CABAC: true, MinWidth: 16, MinHeight: 16, MaxWidth: 4096, MaxHeight: 4096, MaxJPEGBytes: 16 << 20, MaxPasses: 2}
}

// Configure implements ve.Engine.
func (m *Model) Configure(c ve.Config) (ve.Layout, error) {
	return ve.Layout{StreamBytes: 16 << 20}, nil
}

// Decode implements ve.Engine.
func (m *Model) Decode([]byte, int) (ve.DecodeResult, error) {
	m.busy(m.DecodeTime)
	return ve.DecodeResult{}, nil
}

func (m *Model) busy(d time.Duration) {
	if m.Engine != nil {
		m.Engine.Lock()
		defer m.Engine.Unlock()
	}
	if d > 0 {
		time.Sleep(d)
	}
}

// Encode implements ve.Engine.
func (m *Model) Encode(r *ve.EncodeRequest) (ve.EncodeResult, error) {
	m.busy(m.EncodeTime)
	m.mu.Lock()
	m.pass++
	id := m.pass
	m.mu.Unlock()
	bits := m.Complexity * math.Exp2(-float64(r.QP)/6)
	if r.Key {
		bits *= 4
	}
	out := r.Stream[:0]
	for i, u := range r.Units {
		var w h264.BitWriter
		w.Append(u.Data[1:], u.Bits-8)
		if i == len(r.Units)-1 {
			w.AlignOne()
			for len(out)+len(w.Bytes()) < int(bits/8) {
				w.Byte(0xaa)
			}
			w.Trailing()
		}
		out = append(out, h264.StartCode...)
		out = append(out, u.Data[0])
		out = h264.AppendEscaped(out, w.Bytes())
	}
	return ve.EncodeResult{PassID: id, Stream: out}, nil
}

// Close implements ve.Engine.
func (m *Model) Close() error { return nil }
